// Command samplegcode writes web/static/samples/hex-cup.gcode, the sample file for
// trying the G-code upload: go run ./scripts/samplegcode > web/static/samples/hex-cup.gcode
package main

import (
	"fmt"

	"github.com/grigoscope/payprint/internal/gcode/gcodetest"
)

func main() { fmt.Print(gcodetest.Write(gcodetest.Default())) }
