// Package engine implements a real-time, graph-based bus audio mixer built on
// top of [github.com/banditmoscow1337/moho], [github.com/banditmoscow1337/moho/pcm],
// [github.com/banditmoscow1337/moho/dsp], and lock-free command rings.
//
// The audio callback executes with zero heap allocations and no mutex locks:
// game-thread control calls enqueue fixed-size commands into an SPSC ring,
// structural bus-graph changes are published via immutable atomic snapshots,
// and streaming voices exchange decoded float32 PCM over [moho.PCMRing].
package engine

import (
	"errors"
	"math"
	"sync/atomic"

	"github.com/banditmoscow1337/moho/dsp"
	"github.com/banditmoscow1337/moho/pcm"
)

// BusID identifies a mixer bus in the audio graph.
type BusID uint16

// MasterBus is the root output bus of every [Engine].
const MasterBus BusID = 0

const (
	// MaxAuxSends is the fixed number of auxiliary send slots per bus and per voice.
	MaxAuxSends = 4
	// MaxBuses is the maximum number of buses (including MasterBus) in an [Engine].
	MaxBuses = 64
)

var (
	// ErrInvalidBus is returned when a BusID does not refer to an active bus.
	ErrInvalidBus = errors.New("engine: invalid bus ID")
	// ErrBusLimitReached is returned when MaxBuses has been reached.
	ErrBusLimitReached = errors.New("engine: maximum bus limit reached")
	// ErrCycleDetected is returned when a bus parent, aux send, or sidechain
	// routing would introduce a cycle in the audio graph.
	ErrCycleDetected = errors.New("engine: cycle detected in bus graph")
	// ErrInvalidSendSlot is returned when a send slot index is outside [0, MaxAuxSends).
	ErrInvalidSendSlot = errors.New("engine: invalid aux send slot")
	// ErrCommandRingFull is returned when the lock-free control command ring is full.
	ErrCommandRingFull = errors.New("engine: command ring full")
)

// BusConfig describes a new mixer bus created via [Engine.CreateBus].
type BusConfig struct {
	Name   string
	Parent BusID
	Gain   float64
}

// AuxSend routes a bus or voice signal to an auxiliary bus (such as ReverbAux).
type AuxSend struct {
	Target   BusID
	Gain     pcm.GainRamp
	PreFader bool
	Active   bool
}

// BusMetrics holds a lock-free snapshot of a bus's most recent block levels.
type BusMetrics struct {
	PeakL float32
	PeakR float32
	RMS   float32
}

// ParamSetter is an optional interface that a [dsp.Processor] may implement to
// receive lock-free real-time parameter updates via [Engine.SetEffectParam].
type ParamSetter interface {
	SetParam(paramID uint32, value float32)
}

// busNode holds the audio-thread state and pre-allocated planar buffers for one bus.
type busNode struct {
	bufL               []float32
	bufR               []float32
	gain               pcm.GainRamp
	paused             bool
	hasPlayDuringPause bool
	sends              [MaxAuxSends]AuxSend
	sendFadeDone       [MaxAuxSends]atomic.Bool

	peakL atomic.Uint32
	peakR atomic.Uint32
	rms   atomic.Uint32
}

func (b *busNode) storeMetrics(peakL, peakR, rms float32) {
	b.peakL.Store(math.Float32bits(peakL))
	b.peakR.Store(math.Float32bits(peakR))
	b.rms.Store(math.Float32bits(rms))
}

func (b *busNode) loadMetrics() BusMetrics {
	return BusMetrics{
		PeakL: math.Float32frombits(b.peakL.Load()),
		PeakR: math.Float32frombits(b.peakR.Load()),
		RMS:   math.Float32frombits(b.rms.Load()),
	}
}

// busMeta stores the control-thread structural definition of a bus.
type busMeta struct {
	active          bool
	name            string
	parent          BusID
	effects         []dsp.Processor
	sidechainSource BusID
	hasSidechain    bool
	sendTargets     [MaxAuxSends]BusID
	sendActive      [MaxAuxSends]bool
	sendFadingOut   [MaxAuxSends]bool
}

// busSnap is the immutable per-bus routing and effect list read by the audio callback.
type busSnap struct {
	active          bool
	parent          BusID
	effects         []dsp.Processor
	sidechainSource BusID
	hasSidechain    bool
}

// graphSnapshot is an immutable routing snapshot published via atomic.Pointer.
type graphSnapshot struct {
	evalOrder []BusID
	buses     [MaxBuses]busSnap
}

// buildGraphSnapshot topologically sorts all active buses (leaves -> parents ->
// MasterBus, honoring AuxSend targets and SidechainSource dependencies) and
// returns ErrCycleDetected if any cycle exists.
func buildGraphSnapshot(meta *[MaxBuses]busMeta) (*graphSnapshot, error) {
	var inDegree [MaxBuses]int
	var adj [MaxBuses][]BusID
	activeCount := 0

	addEdge := func(from, to BusID) error {
		if from == to {
			return ErrCycleDetected
		}
		// Deduplicate edges between the same pair.
		for _, existing := range adj[from] {
			if existing == to {
				return nil
			}
		}
		adj[from] = append(adj[from], to)
		inDegree[to]++
		return nil
	}

	for id := BusID(0); id < MaxBuses; id++ {
		m := &meta[id]
		if !m.active {
			continue
		}
		activeCount++
		if id != MasterBus {
			if int(m.parent) >= MaxBuses || !meta[m.parent].active {
				return nil, ErrInvalidBus
			}
			if err := addEdge(id, m.parent); err != nil {
				return nil, err
			}
		}
		if m.hasSidechain {
			if int(m.sidechainSource) >= MaxBuses || !meta[m.sidechainSource].active {
				return nil, ErrInvalidBus
			}
			// SidechainSource must be evaluated before the ducked bus.
			if err := addEdge(m.sidechainSource, id); err != nil {
				return nil, err
			}
		}
		for s := range MaxAuxSends {
			if !m.sendActive[s] {
				continue
			}
			target := m.sendTargets[s]
			if int(target) >= MaxBuses || !meta[target].active {
				return nil, ErrInvalidBus
			}
			// Sending bus must be evaluated before its aux target.
			if err := addEdge(id, target); err != nil {
				return nil, err
			}
		}
	}

	// Kahn's topological sort; keep deterministic order by scanning lowest IDs first.
	order := make([]BusID, 0, activeCount)
	var queue [MaxBuses]BusID
	qHead, qTail := 0, 0
	for id := BusID(0); id < MaxBuses; id++ {
		if meta[id].active && inDegree[id] == 0 {
			queue[qTail] = id
			qTail++
		}
	}

	for qHead < qTail {
		u := queue[qHead]
		qHead++
		order = append(order, u)
		for _, v := range adj[u] {
			inDegree[v]--
			if inDegree[v] == 0 {
				queue[qTail] = v
				qTail++
			}
		}
	}

	if len(order) != activeCount {
		return nil, ErrCycleDetected
	}

	snap := &graphSnapshot{
		evalOrder: order,
	}
	for id := BusID(0); id < MaxBuses; id++ {
		m := &meta[id]
		if !m.active {
			continue
		}
		var fx []dsp.Processor
		if len(m.effects) > 0 {
			fx = make([]dsp.Processor, len(m.effects))
			copy(fx, m.effects)
		}
		snap.buses[id] = busSnap{
			active:          true,
			parent:          m.parent,
			effects:         fx,
			sidechainSource: m.sidechainSource,
			hasSidechain:    m.hasSidechain,
		}
	}
	return snap, nil
}
