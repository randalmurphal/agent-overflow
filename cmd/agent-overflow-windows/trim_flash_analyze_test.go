package main

// Frame analysis for the trim flash experiment (trim_flash_windows_test.go).
// Platform-independent so its detector test runs on every OS.
//
// Each frame is compared with its neighbours. A one-frame flash is a frame
// that differs from both neighbours while the neighbours match each other:
//
//	flash1 = min(diff(i-1,i), diff(i,i+1)) - diff(i-1,i+1)
//
// A two-frame flash is the same test across frames i and i+1:
//
//	flash2 = min(diff(i-1,i), diff(i+1,i+2)) - diff(i-1,i+2)
//
// diff is the fraction of pixels whose largest channel delta exceeds 16.

import (
	"fmt"
	"image"
	"image/color"
	"image/png"
	"math"
	"os"
	"testing"
)

const (
	flashPixelDelta   = 16
	flashUniformDelta = 12
	// flashFlagScore flags a frame whose flash score covers at least 5% of
	// the frame.
	flashFlagScore = 0.05
	// flashJumpScore flags a frame that changed at least 25% of its pixels.
	flashJumpScore = 0.25
)

// flashFrame is one captured frame as packed RGB.
type flashFrame struct {
	TsUs int64
	W, H int
	RGB  []byte
}

type frameMetric struct {
	Index      int     `json:"index"`
	TMs        float64 `json:"tMs"`
	DtPrevMs   float64 `json:"dtPrevMs"`
	DiffPrev   float64 `json:"diffPrev"`
	DiffNext   float64 `json:"diffNext"`
	Bridge1    float64 `json:"bridge1"`
	Flash1     float64 `json:"flash1"`
	Bridge2    float64 `json:"bridge2"`
	Flash2     float64 `json:"flash2"`
	Uniform    float64 `json:"uniform"`
	MeanLuma   float64 `json:"meanLuma"`
	MeanR      float64 `json:"meanR"`
	MeanG      float64 `json:"meanG"`
	MeanB      float64 `json:"meanB"`
	Flagged    bool    `json:"flagged"`
	FlagReason string  `json:"flagReason,omitempty"`
}

type captureAnalysis struct {
	Frames           int           `json:"frames"`
	W                int           `json:"w"`
	H                int           `json:"h"`
	DurationMs       float64       `json:"durationMs"`
	MaxDiffPrev      float64       `json:"maxDiffPrev"`
	MaxDiffPrevFrame int           `json:"maxDiffPrevFrame"`
	MaxFlash1        float64       `json:"maxFlash1"`
	MaxFlash1Frame   int           `json:"maxFlash1Frame"`
	MaxFlash2        float64       `json:"maxFlash2"`
	MaxFlash2Frame   int           `json:"maxFlash2Frame"`
	Outliers         []frameMetric `json:"outliers"`
	Metrics          []frameMetric `json:"-"`
}

func frameDiff(a, b flashFrame) float64 {
	if a.W != b.W || a.H != b.H || len(a.RGB) == 0 {
		return 1
	}
	changed := 0
	for p := 0; p+2 < len(a.RGB); p += 3 {
		if absDiff(a.RGB[p], b.RGB[p]) > flashPixelDelta ||
			absDiff(a.RGB[p+1], b.RGB[p+1]) > flashPixelDelta ||
			absDiff(a.RGB[p+2], b.RGB[p+2]) > flashPixelDelta {
			changed++
		}
	}
	return float64(changed) / float64(len(a.RGB)/3)
}

func absDiff(a, b byte) int {
	if a > b {
		return int(a - b)
	}
	return int(b - a)
}

func frameStats(f flashFrame) (uniform, luma, r, g, b float64) {
	n := len(f.RGB) / 3
	if n == 0 {
		return 0, 0, 0, 0, 0
	}
	r0, g0, b0 := f.RGB[0], f.RGB[1], f.RGB[2]
	same := 0
	var sr, sg, sb float64
	for p := 0; p+2 < len(f.RGB); p += 3 {
		cr, cg, cb := f.RGB[p], f.RGB[p+1], f.RGB[p+2]
		sr += float64(cr)
		sg += float64(cg)
		sb += float64(cb)
		if absDiff(cr, r0) <= flashUniformDelta && absDiff(cg, g0) <= flashUniformDelta && absDiff(cb, b0) <= flashUniformDelta {
			same++
		}
	}
	fn := float64(n)
	r, g, b = sr/fn, sg/fn, sb/fn
	return float64(same) / fn, 0.2126*r + 0.7152*g + 0.0722*b, r, g, b
}

func round4(v float64) float64 { return math.Round(v*10000) / 10000 }

// analyzeFrames scores every frame. Frames must be in capture order.
func analyzeFrames(frames []flashFrame) captureAnalysis {
	out := captureAnalysis{Frames: len(frames), MaxDiffPrevFrame: -1, MaxFlash1Frame: -1, MaxFlash2Frame: -1}
	if len(frames) == 0 {
		return out
	}
	out.W, out.H = frames[0].W, frames[0].H
	t0 := frames[0].TsUs
	out.DurationMs = float64(frames[len(frames)-1].TsUs-t0) / 1000
	diffs := make([]float64, len(frames)) // diffs[i] = diff(i-1, i)
	for i := 1; i < len(frames); i++ {
		diffs[i] = frameDiff(frames[i-1], frames[i])
	}
	for i := range frames {
		m := frameMetric{Index: i, TMs: float64(frames[i].TsUs-t0) / 1000}
		if i > 0 {
			m.DtPrevMs = float64(frames[i].TsUs-frames[i-1].TsUs) / 1000
			m.DiffPrev = diffs[i]
		}
		if i+1 < len(frames) {
			m.DiffNext = diffs[i+1]
		}
		if i > 0 && i+1 < len(frames) {
			m.Bridge1 = frameDiff(frames[i-1], frames[i+1])
			m.Flash1 = math.Min(m.DiffPrev, m.DiffNext) - m.Bridge1
		}
		if i > 0 && i+2 < len(frames) {
			m.Bridge2 = frameDiff(frames[i-1], frames[i+2])
			m.Flash2 = math.Min(m.DiffPrev, diffs[i+2]) - m.Bridge2
		}
		m.Uniform, m.MeanLuma, m.MeanR, m.MeanG, m.MeanB = frameStats(frames[i])
		var reasons []string
		if m.Flash1 >= flashFlagScore {
			reasons = append(reasons, fmt.Sprintf("flash1=%.1f%%", m.Flash1*100))
		}
		if m.Flash2 >= flashFlagScore {
			reasons = append(reasons, fmt.Sprintf("flash2=%.1f%%", m.Flash2*100))
		}
		if m.DiffPrev >= flashJumpScore {
			reasons = append(reasons, fmt.Sprintf("jump=%.1f%%", m.DiffPrev*100))
		}
		if len(reasons) > 0 {
			m.Flagged = true
			m.FlagReason = fmt.Sprint(reasons)
		}
		for _, p := range []*float64{&m.TMs, &m.DtPrevMs, &m.DiffPrev, &m.DiffNext, &m.Bridge1, &m.Flash1, &m.Bridge2, &m.Flash2, &m.Uniform, &m.MeanLuma, &m.MeanR, &m.MeanG, &m.MeanB} {
			*p = round4(*p)
		}
		if m.DiffPrev > out.MaxDiffPrev {
			out.MaxDiffPrev, out.MaxDiffPrevFrame = m.DiffPrev, i
		}
		if m.Flash1 > out.MaxFlash1 {
			out.MaxFlash1, out.MaxFlash1Frame = m.Flash1, i
		}
		if m.Flash2 > out.MaxFlash2 {
			out.MaxFlash2, out.MaxFlash2Frame = m.Flash2, i
		}
		if m.Flagged {
			out.Outliers = append(out.Outliers, m)
		}
		out.Metrics = append(out.Metrics, m)
	}
	return out
}

// plantedHits counts the distinct planted flashes a capture shows: runs of
// consecutive frames that are mostly the planted magenta, split by run
// length so a one-frame plant is told from a stretched one.
func plantedHits(frames []flashFrame) (runs []int) {
	run := 0
	for _, f := range frames {
		if isPlanted(f) {
			run++
			continue
		}
		if run > 0 {
			runs = append(runs, run)
		}
		run = 0
	}
	if run > 0 {
		runs = append(runs, run)
	}
	return runs
}

func isPlanted(f flashFrame) bool {
	n := len(f.RGB) / 3
	if n == 0 {
		return false
	}
	hit := 0
	for p := 0; p+2 < len(f.RGB); p += 3 {
		if f.RGB[p] > 200 && f.RGB[p+1] < 60 && f.RGB[p+2] > 200 {
			hit++
		}
	}
	return float64(hit)/float64(n) > 0.8
}

func writeFramePNG(path string, f flashFrame) error {
	img := image.NewNRGBA(image.Rect(0, 0, f.W, f.H))
	for y := 0; y < f.H; y++ {
		for x := 0; x < f.W; x++ {
			p := (y*f.W + x) * 3
			img.SetNRGBA(x, y, color.NRGBA{f.RGB[p], f.RGB[p+1], f.RGB[p+2], 255})
		}
	}
	out, err := os.Create(path)
	if err != nil {
		return err
	}
	if err := png.Encode(out, img); err != nil {
		_ = out.Close()
		return err
	}
	return out.Close()
}

func imageToFrame(img image.Image, tsUs int64) flashFrame {
	b := img.Bounds()
	f := flashFrame{TsUs: tsUs, W: b.Dx(), H: b.Dy(), RGB: make([]byte, 0, b.Dx()*b.Dy()*3)}
	for y := b.Min.Y; y < b.Max.Y; y++ {
		for x := b.Min.X; x < b.Max.X; x++ {
			r, g, bl, _ := img.At(x, y).RGBA()
			f.RGB = append(f.RGB, byte(r>>8), byte(g>>8), byte(bl>>8))
		}
	}
	return f
}

func solidFrame(ts int64, w, h int, r, g, b byte) flashFrame {
	f := flashFrame{TsUs: ts, W: w, H: h, RGB: make([]byte, w*h*3)}
	for p := 0; p < len(f.RGB); p += 3 {
		f.RGB[p], f.RGB[p+1], f.RGB[p+2] = r, g, b
	}
	return f
}

// TestTrimFlashDetector proves the analyzer flags a planted one-frame and
// two-frame flash, and does not flag a lasting change or a steady scene.
func TestTrimFlashDetector(t *testing.T) {
	bg := func(ts int64) flashFrame { return solidFrame(ts, 40, 30, 22, 22, 30) }
	magenta := func(ts int64) flashFrame { return solidFrame(ts, 40, 30, 255, 0, 255) }
	changed := func(ts int64) flashFrame {
		f := bg(ts)
		for p := 0; p < len(f.RGB)/2; p++ {
			f.RGB[p] = 200
		}
		return f
	}

	one := analyzeFrames([]flashFrame{bg(0), bg(16), magenta(33), bg(50), bg(66)})
	if one.MaxFlash1 < 0.99 || one.MaxFlash1Frame != 2 {
		t.Fatalf("one-frame flash: maxFlash1 %.3f at %d, want ~1 at 2", one.MaxFlash1, one.MaxFlash1Frame)
	}
	two := analyzeFrames([]flashFrame{bg(0), bg(16), magenta(33), magenta(50), bg(66), bg(83)})
	if two.MaxFlash2 < 0.99 || two.MaxFlash2Frame != 2 {
		t.Fatalf("two-frame flash: maxFlash2 %.3f at %d, want ~1 at 2", two.MaxFlash2, two.MaxFlash2Frame)
	}
	if two.MaxFlash1 >= flashFlagScore {
		t.Fatalf("two-frame flash scored as one-frame: %.3f", two.MaxFlash1)
	}
	step := analyzeFrames([]flashFrame{bg(0), bg(16), changed(33), changed(50), changed(66)})
	if step.MaxFlash1 >= flashFlagScore || step.MaxFlash2 >= flashFlagScore {
		t.Fatalf("lasting change flagged as flash: %.3f / %.3f", step.MaxFlash1, step.MaxFlash2)
	}
	if got := plantedHits([]flashFrame{bg(0), magenta(1), bg(2), magenta(3), magenta(4), bg(5)}); fmt.Sprint(got) != "[1 2]" {
		t.Fatalf("plantedHits = %v, want [1 2]", got)
	}
}
