package spatial_test

import (
	"fmt"

	"github.com/banditmoscow1337/moho/spatial"
)

func ExampleCompute() {
	listener := spatial.DefaultListener()
	src := spatial.DefaultSource()
	src.Position = [3]float32{4, 0, -2} // to the right and ahead of listener
	env := spatial.DefaultEnvironment()

	res := spatial.Compute(listener, src, env, 48000)
	fmt.Println(
		res.GainR > res.GainL,
		res.DelaySamplesL > 0 && res.DelaySamplesR == 0,
		res.DopplerPitch == 1,
	)
	// Output:
	// true true true
}
