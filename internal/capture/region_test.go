package capture

import (
	"errors"
	"math"
	"testing"
)

func TestClampRegion(t *testing.T) {
	tests := []struct {
		name             string
		in               Region
		screenW, screenH int
		want             Region
		wantErr          bool
	}{
		{
			name:    "exact even inside screen",
			in:      Region{X: 100, Y: 50, W: 640, H: 480},
			screenW: 1440, screenH: 900,
			want: Region{X: 100, Y: 50, W: 640, H: 480},
		},
		{
			name:    "odd dimensions rounded down to even",
			in:      Region{X: 11, Y: 13, W: 101, H: 55},
			screenW: 1440, screenH: 900,
			want: Region{X: 11, Y: 13, W: 100, H: 54},
		},
		{
			name:    "clamps negative origin and right/bottom overflow",
			in:      Region{X: -20, Y: -15, W: 2000, H: 1500},
			screenW: 1440, screenH: 900,
			want: Region{X: 0, Y: 0, W: 1440, H: 900},
		},
		{
			name:    "partial negative overlap clamps and rounds down",
			in:      Region{X: -10, Y: -5, W: 101, H: 40},
			screenW: 1440, screenH: 900,
			want: Region{X: 0, Y: 0, W: 90, H: 34},
		},
		{
			name:    "partial right/bottom overlap",
			in:      Region{X: 1400, Y: 880, W: 100, H: 100},
			screenW: 1440, screenH: 900,
			want: Region{X: 1400, Y: 880, W: 40, H: 20},
		},
		{
			name:    "minimum valid 2x2 at bottom-right corner",
			in:      Region{X: 1438, Y: 898, W: 2, H: 2},
			screenW: 1440, screenH: 900,
			want: Region{X: 1438, Y: 898, W: 2, H: 2},
		},
		{
			name:    "large overflow values clamp safely",
			in:      Region{X: 10, Y: 20, W: math.MaxInt, H: math.MaxInt},
			screenW: 1440, screenH: 900,
			want: Region{X: 10, Y: 20, W: 1430, H: 880},
		},
		{
			name:    "odd screen clamps to even width and height",
			in:      Region{X: 0, Y: 0, W: 1281, H: 721},
			screenW: 1281, screenH: 721,
			want: Region{X: 0, Y: 0, W: 1280, H: 720},
		},
		{
			name:    "zero width rejected",
			in:      Region{X: 0, Y: 0, W: 0, H: 100},
			screenW: 1440, screenH: 900,
			wantErr: true,
		},
		{
			name:    "negative height rejected",
			in:      Region{X: 0, Y: 0, W: 100, H: -4},
			screenW: 1440, screenH: 900,
			wantErr: true,
		},
		{
			name:    "width 1 rounds below 2",
			in:      Region{X: 10, Y: 10, W: 1, H: 10},
			screenW: 1440, screenH: 900,
			wantErr: true,
		},
		{
			name:    "clamped width 1 at right edge rejected",
			in:      Region{X: 1439, Y: 10, W: 50, H: 50},
			screenW: 1440, screenH: 900,
			wantErr: true,
		},
		{
			name:    "completely off screen right",
			in:      Region{X: 1440, Y: 0, W: 100, H: 100},
			screenW: 1440, screenH: 900,
			wantErr: true,
		},
		{
			name:    "completely off screen left",
			in:      Region{X: -100, Y: 0, W: 100, H: 100},
			screenW: 1440, screenH: 900,
			wantErr: true,
		},
		{
			name:    "invalid screen dimensions",
			in:      Region{X: 0, Y: 0, W: 100, H: 100},
			screenW: 0, screenH: 900,
			wantErr: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ClampRegion(tc.in, tc.screenW, tc.screenH)
			if tc.wantErr {
				if !errors.Is(err, ErrInvalidRegion) {
					t.Fatalf("ClampRegion(%+v) = (%+v, %v), want ErrInvalidRegion", tc.in, got, err)
				}
				return
			}
			if err != nil {
				t.Fatalf("ClampRegion(%+v) unexpected error: %v", tc.in, err)
			}
			if got != tc.want {
				t.Fatalf("ClampRegion(%+v) = %+v, want %+v", tc.in, got, tc.want)
			}
		})
	}
}
