package capture

import "errors"

// Region is a screen-pixel rectangle captured at full 1:1 resolution.
type Region struct {
	X int `json:"x"`
	Y int `json:"y"`
	W int `json:"w"`
	H int `json:"h"`
}

// ErrInvalidRegion reports a capture region that is empty, out of bounds, or
// smaller than 2x2 pixels after clamping and even-rounding for H.264 (I420).
var ErrInvalidRegion = errors.New("invalid capture region")

// ClampRegion clamps r to [0, screenW] x [0, screenH] and rounds the resulting
// width and height down to even integers >= 2 (as H.264 I420 requires).
func ClampRegion(r Region, screenW, screenH int) (Region, error) {
	if r.W <= 0 || r.H <= 0 || screenW < 2 || screenH < 2 {
		return Region{}, ErrInvalidRegion
	}
	if r.X >= screenW || r.Y >= screenH {
		return Region{}, ErrInvalidRegion
	}

	x1, x2 := clampSpan(r.X, r.W, screenW)
	y1, y2 := clampSpan(r.Y, r.H, screenH)
	if x2 <= x1 || y2 <= y1 {
		return Region{}, ErrInvalidRegion
	}

	w := (x2 - x1) &^ 1
	h := (y2 - y1) &^ 1
	if w < 2 || h < 2 {
		return Region{}, ErrInvalidRegion
	}
	return Region{X: x1, Y: y1, W: w, H: h}, nil
}

// clampSpan clamps [pos, pos+length] to [0, limit] without signed overflow.
// Caller guarantees length > 0, limit > 0, and pos < limit.
func clampSpan(pos, length, limit int) (int, int) {
	if pos < 0 {
		// pos < 0 and length > 0: pos + length cannot overflow.
		end := min(pos+length, limit)
		return 0, end
	}
	if length >= limit-pos {
		return pos, limit
	}
	return pos, pos + length
}
