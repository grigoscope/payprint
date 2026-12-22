package job

import (
	"errors"
	"fmt"
	"math"

	"github.com/grigoscope/payprint/internal/gcode"
)

// ErrUnknownModel is returned for a model name that is not in Models.
var ErrUnknownModel = errors.New("unknown model")

// Layer describes one printed layer: its shape (for the UI) and its price.
type Layer struct {
	Index      int   `json:"index"`      // 1-based
	Shape      Shape `json:"shape"`      // geometry the UI renders
	AreaMM2    int64 `json:"area_mm2"`   // printed cross-section area
	Price      int64 `json:"price"`      // stroops for this layer
	Cumulative int64 `json:"cumulative"` // stroops for layers 1..Index; the commitment amount

	// Uploaded G-code only.
	FilamentUM int64 `json:"filament_um,omitempty"` // filament extruded, micrometres
	TimeMS     int64 `json:"time_ms,omitempty"`     // estimated machine time
	GCode      *Span `json:"gcode,omitempty"`       // where the layer is in the file
}

// Span is a byte range [Start, End) of the job's G-code file.
type Span struct {
	Start int64 `json:"start"`
	End   int64 `json:"end"`
}

// Shape is the cross-section of a layer.
type Shape struct {
	Kind     string `json:"kind"`               // "square" | "ring" | "disc" | "path" (G-code)
	SizeMM   int64  `json:"size_mm,omitempty"`  // square side
	OuterMM  int64  `json:"outer_mm,omitempty"` // ring/disc outer radius
	InnerMM  int64  `json:"inner_mm,omitempty"` // ring inner radius
	HeightMM int64  `json:"height_mm"`          // layer height
	// G-code layers are thinner than a millimetre: height in micrometres.
	// Their toolpaths are served separately (GET /jobs/{id}/preview).
	HeightUM int64 `json:"height_um,omitempty"`
	WidthUM  int64 `json:"width_um,omitempty"` // bounding box of the whole part
	DepthUM  int64 `json:"depth_um,omitempty"`
}

// Pricing: integer stroops only.
const (
	// LayerBaseFee covers machine time per layer regardless of size.
	LayerBaseFee int64 = 200_000 // 0.02 XLM
	// StroopsPerMM2 prices material.
	StroopsPerMM2 int64 = 1_000
	layerHeightMM int64 = 2

	// G-code pricing: machine time per layer, material and machine time.
	// StroopsPerFilamentMM is 0.2 XLM per metre of filament.
	StroopsPerFilamentMM int64 = 2_000
	// StroopsPerMachineSecond is 0.18 XLM per hour of moves.
	StroopsPerMachineSecond int64 = 50
)

// ModelGCode is the model name of a job made from an uploaded file.
const ModelGCode = "gcode"

// Models lists the printable demo models.
var Models = []string{"cube", "vase"}

// BuildLayers slices a model into priced layers.
func BuildLayers(model string) ([]Layer, error) {
	var shapes []Shape
	switch model {
	case "cube":
		// 40 mm cube, solid, 20 layers of 2 mm.
		for i := 0; i < 20; i++ {
			shapes = append(shapes, Shape{Kind: "square", SizeMM: 40, HeightMM: layerHeightMM})
		}
	case "vase":
		// 60 mm vase, 30 layers: a solid disc bottom, then 2 mm walls
		// whose radius bulges from 12 mm to 23 mm and back to 15 mm.
		for i := 0; i < 30; i++ {
			r := 12 + int64(i*(36-i))/28
			if i == 0 {
				shapes = append(shapes, Shape{Kind: "disc", OuterMM: r, HeightMM: layerHeightMM})
				continue
			}
			shapes = append(shapes, Shape{Kind: "ring", OuterMM: r, InnerMM: r - 2, HeightMM: layerHeightMM})
		}
	default:
		return nil, fmt.Errorf("%w %q (want cube or vase)", ErrUnknownModel, model)
	}
	layers := make([]Layer, len(shapes))
	for i, s := range shapes {
		area := s.area()
		layers[i] = Layer{Shape: s, AreaMM2: area, Price: LayerBaseFee + area*StroopsPerMM2}
	}
	return number(layers), nil
}

// GCodeLayers prices the steps of a parsed G-code file: a base fee per step,
// the filament it extrudes and its estimated machine time.
func GCodeLayers(r *gcode.Result) []Layer {
	width := int64(math.Round(1000 * max(0, r.MaxX-r.MinX)))
	depth := int64(math.Round(1000 * max(0, r.MaxY-r.MinY)))
	layers := make([]Layer, len(r.Steps))
	for i, s := range r.Steps {
		fil := int64(math.Round(1000 * s.FilamentMM))
		ms := int64(math.Round(1000 * s.Seconds))
		layers[i] = Layer{
			Shape:      Shape{Kind: "path", HeightUM: max(1, int64(math.Round(1000*s.Height))), WidthUM: width, DepthUM: depth},
			FilamentUM: fil,
			TimeMS:     ms,
			Price:      LayerBaseFee + fil*StroopsPerFilamentMM/1000 + ms*StroopsPerMachineSecond/1000,
			GCode:      &Span{Start: s.Start, End: s.End},
		}
	}
	return number(layers)
}

func number(layers []Layer) []Layer {
	var cum int64
	for i := range layers {
		cum += layers[i].Price
		layers[i].Index, layers[i].Cumulative = i+1, cum
	}
	return layers
}

// area uses pi ~= 355/113, rounded down, all integer.
func (s Shape) area() int64 {
	switch s.Kind {
	case "square":
		return s.SizeMM * s.SizeMM
	case "disc":
		return 355 * s.OuterMM * s.OuterMM / 113
	case "ring":
		return 355 * (s.OuterMM*s.OuterMM - s.InnerMM*s.InnerMM) / 113
	}
	return 0
}
