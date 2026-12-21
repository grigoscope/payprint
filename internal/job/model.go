package job

import (
	"errors"
	"fmt"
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
}

// Shape is the cross-section of a layer.
type Shape struct {
	Kind     string `json:"kind"`               // "square" | "ring" | "disc"
	SizeMM   int64  `json:"size_mm,omitempty"`  // square side
	OuterMM  int64  `json:"outer_mm,omitempty"` // ring/disc outer radius
	InnerMM  int64  `json:"inner_mm,omitempty"` // ring inner radius
	HeightMM int64  `json:"height_mm"`          // layer height
}

// Pricing: integer stroops only.
const (
	// LayerBaseFee covers machine time per layer regardless of size.
	LayerBaseFee int64 = 200_000 // 0.02 XLM
	// StroopsPerMM2 prices material.
	StroopsPerMM2 int64 = 1_000
	layerHeightMM int64 = 2
)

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
	var cum int64
	for i, s := range shapes {
		area := s.area()
		price := LayerBaseFee + area*StroopsPerMM2
		cum += price
		layers[i] = Layer{Index: i + 1, Shape: s, AreaMM2: area, Price: price, Cumulative: cum}
	}
	return layers, nil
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
