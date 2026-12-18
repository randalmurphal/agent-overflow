//go:build darwin

package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"image"
	_ "image/png"
	"math"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

type harnessRect struct {
	X int `json:"x"`
	Y int `json:"y"`
	W int `json:"w"`
	H int `json:"h"`
}

type harnessScroll struct {
	Top    int `json:"top"`
	Height int `json:"height"`
	Client int `json:"client"`
}

type harnessElementMatch struct {
	Rect      harnessRect    `json:"rect"`
	Visible   bool           `json:"visible"`
	Clipped   bool           `json:"clipped"`
	AriaLabel string         `json:"ariaLabel"`
	Scroll    *harnessScroll `json:"scroll,omitempty"`
}

type harnessElementReply struct {
	First   *harnessElementMatch  `json:"first"`
	Matches []harnessElementMatch `json:"matches"`
}

type harnessWindowSnapshotReply struct {
	PNG    []byte `json:"pngBase64"`
	Width  int    `json:"width"`
	Height int    `json:"height"`
}

type iconBBox struct {
	label     string
	w, h      int
	boxPixW   float64
	bg        [3]uint8
	peakDelta int
}

// verifyFractionalZoomScrollIconPixels verifies that macOS WKWebView preserves
// sprite-masked ToolKindIcon painted geometry across fractional-rem zoom
// (fontSize=11) and repeated scroll/repaint cycles inside ActivityRun.
func verifyFractionalZoomScrollIconPixels(t *testing.T, exited <-chan struct{}, bin, dataRoot string) {
	t.Helper()

	threadID := seedIconScrollThread(t, bin, dataRoot)

	if out, err := harness(bin, dataRoot, "-o", "json", "rpc", "HarnessUIQuery", `{"v":1,"kind":"zoom","fontSize":11}`); err != nil {
		t.Fatalf("HarnessUIQuery zoom: %v: %s", err, out)
	}
	defer func() {
		_, _ = harness(bin, dataRoot, "-o", "json", "rpc", "HarnessUIQuery", `{"v":1,"kind":"zoom","fontSize":13}`)
	}()

	openSpec := fmt.Sprintf(`{"v":1,"kind":"open","threadId":%q}`, threadID)
	poll(t, exited, "seeded thread to open in the background window", func() bool {
		_, err := harness(bin, dataRoot, "-o", "json", "rpc", "HarnessUIQuery", openSpec)
		return err == nil
	})

	var clipRect harnessRect
	var startScrollTop int
	var beforeIcons []harnessElementMatch
	poll(t, exited, "scrollable ActivityRun with visible mask icons", func() bool {
		clip, ok := queryElement(bin, dataRoot, `[data-testid="activity-run-clip"]`, true, 0)
		if !ok || clip.First == nil || !clip.First.Visible || clip.First.Scroll == nil {
			return false
		}
		if clip.First.Scroll.Height <= clip.First.Scroll.Client+100 {
			return false
		}
		icons, ok := queryElement(bin, dataRoot, `[data-testid="activity-run-clip"] .mask-icon`, false, 64)
		if !ok {
			return false
		}
		visible := unfadedClipIcons(clip.First.Rect, icons.Matches)
		if distinctKindCount(visible) < 3 {
			return false
		}
		clipRect = clip.First.Rect
		startScrollTop = clip.First.Scroll.Top
		beforeIcons = visible
		return true
	})

	beforeSnap := takeWindowSnapshot(t, bin, dataRoot)
	beforeMeasured, scaleX := measureVisibleIcons(t, beforeSnap, beforeIcons)
	beforeByKind := widestByKind(beforeMeasured)
	if len(beforeByKind) < 3 {
		t.Fatalf("measured only %d icon kinds before scroll (%+v), want at least 3", len(beforeByKind), beforeByKind)
	}

	// Derive initial direction from scrollTop and interleave short scroll
	// passes with snapshots so WKWebView performs multiple repaints across the
	// clip. Under mask-size:contain, each repaint compounds horizontal shrink.
	baseDelta := 14
	if startScrollTop > 0 {
		baseDelta = -14
	}
	var afterSnap harnessWindowSnapshotReply
	for pass := 0; pass < 6; pass++ {
		deltaY := baseDelta
		if pass%2 == 1 {
			deltaY = -baseDelta
		}
		spec := fmt.Sprintf(`{"v":1,"kind":"scroll","selector":"[data-testid=\"activity-run-clip\"]","deltaY":%d,"frames":20}`, deltaY)
		scrollOut, err := harness(bin, dataRoot, "-o", "json", "rpc", "HarnessUIQuery", spec)
		if err != nil {
			t.Fatalf("HarnessUIQuery scroll pass %d: %v: %s", pass, err, scrollOut)
		}
		var scrollRes struct {
			StartTop int `json:"startTop"`
			EndTop   int `json:"endTop"`
		}
		if err := json.Unmarshal(scrollOut, &scrollRes); err != nil {
			t.Fatalf("decode scroll pass %d result: %v: %s", pass, err, scrollOut)
		}
		if scrollRes.StartTop == scrollRes.EndTop {
			t.Fatalf("activity-run-clip did not scroll on pass %d (startTop=%d endTop=%d)", pass, scrollRes.StartTop, scrollRes.EndTop)
		}
		afterSnap = takeWindowSnapshot(t, bin, dataRoot)
	}

	afterElem, ok := queryElement(bin, dataRoot, `[data-testid="activity-run-clip"] .mask-icon`, false, 64)
	if !ok {
		t.Fatal("failed to read post-scroll .mask-icon rects")
	}
	afterIcons := unfadedClipIcons(clipRect, afterElem.Matches)
	afterMeasured, _ := measureVisibleIcons(t, afterSnap, afterIcons)

	allowedShrink := max(1, int(math.Round(scaleX)))
	comparedKinds := make(map[string]struct{})
	for _, after := range afterMeasured {
		before, seen := beforeByKind[after.label]
		if !seen {
			continue
		}
		comparedKinds[after.label] = struct{}{}
		minNonEmpty := int(math.Floor(0.55 * after.boxPixW))
		if after.w < minNonEmpty || after.h < minNonEmpty {
			t.Errorf("icon %q collapsed after scroll: painted %dx%d px (box %.1fpx, before %dx%d, bg=%v, peakDelta=%d)",
				after.label, after.w, after.h, after.boxPixW, before.w, before.h, after.bg, after.peakDelta)
			continue
		}
		if after.w < before.w-allowedShrink {
			t.Errorf("icon %q shrunk horizontally across scroll: before=%dx%d after=%dx%d (allowed <=%dpx at scale %.2f, bg=%v, peakDelta=%d)",
				after.label, before.w, before.h, after.w, after.h, allowedShrink, scaleX, after.bg, after.peakDelta)
		}
		if after.label == "fetch" || after.label == "think" {
			minSymmetricW := int(math.Ceil(0.85 * float64(after.h)))
			if after.w < minSymmetricW {
				t.Errorf("symmetric icon %q lost horizontal aspect ratio: painted %dx%d px (want w>=%d for h=%d, bg=%v, peakDelta=%d)",
					after.label, after.w, after.h, minSymmetricW, after.h, after.bg, after.peakDelta)
			}
		}
	}
	if len(comparedKinds) < 3 {
		t.Fatalf("compared only %d icon kinds across scroll (before=%+v after=%+v), want at least 3",
			len(comparedKinds), beforeByKind, afterMeasured)
	}
	t.Logf("fractional-zoom WKWebView icon pixel check (%d kinds, scale=%.2f): before=%+v after=%+v",
		len(comparedKinds), scaleX, beforeByKind, widestByKind(afterMeasured))
}

func seedIconScrollThread(t *testing.T, bin, dataRoot string) string {
	t.Helper()
	type seedItem struct {
		Kind     string `json:"kind"`
		ToolName string `json:"toolName,omitempty"`
		Summary  string `json:"summary"`
		Status   string `json:"status,omitempty"`
	}
	pattern := []seedItem{
		{Kind: "tool_call", ToolName: "WebFetch", Summary: "https://example.com/step-%d", Status: "completed"},
		{Kind: "tool_call", ToolName: "Bash", Summary: "Bash: inspect workspace step %d", Status: "completed"},
		{Kind: "thinking", Summary: "Thinking through step %d alongside global style rules reveals that layout parameters differ across frames and backing store tiles."},
		{Kind: "tool_call", ToolName: "Write", Summary: "workspace/file-%d.txt", Status: "completed"},
	}
	// 24 rows stay well under element limit=64 while still overflowing the clip.
	items := make([]seedItem, 24)
	for i := range items {
		item := pattern[i%len(pattern)]
		item.Summary = fmt.Sprintf(item.Summary, i)
		items[i] = item
	}
	spec := map[string]any{
		"projects": []map[string]any{{
			"name": "wk-icon-render-smoke",
			"repo": map[string]any{},
			"threads": []map[string]any{{
				"title":    "WKWebView Icon Render Smoke",
				"provider": "claude",
				"turns":    []map[string]any{{"userText": "Verify icon rendering under scroll", "items": items}},
			}},
		}},
	}
	payload, err := json.Marshal(spec)
	if err != nil {
		t.Fatalf("marshal seed spec: %v", err)
	}
	cmd := exec.Command(filepath.Join(bin, "ao-harness"), "--instance", dataRoot, "-o", "json", "seed", "-f", "-")
	cmd.Stdin = bytes.NewReader(payload)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("seed icon scroll thread: %v: %s", err, out)
	}
	var seeded struct {
		Projects []struct {
			ThreadIDs []string `json:"threadIds"`
		} `json:"projects"`
	}
	if err := json.Unmarshal(out, &seeded); err != nil {
		t.Fatalf("decode seed output: %v: %s", err, out)
	}
	if len(seeded.Projects) == 0 || len(seeded.Projects[0].ThreadIDs) == 0 {
		t.Fatalf("seed returned no thread id: %s", out)
	}
	return seeded.Projects[0].ThreadIDs[0]
}

func queryElement(bin, dataRoot, selector string, includeScroll bool, limit int) (harnessElementReply, bool) {
	spec := map[string]any{"v": 1, "kind": "element", "selector": selector}
	if includeScroll {
		spec["includeScroll"] = true
	}
	if limit > 0 {
		spec["limit"] = limit
	}
	rawSpec, err := json.Marshal(spec)
	if err != nil {
		return harnessElementReply{}, false
	}
	out, err := harness(bin, dataRoot, "-o", "json", "rpc", "HarnessUIQuery", string(rawSpec))
	if err != nil {
		return harnessElementReply{}, false
	}
	var reply harnessElementReply
	if err := json.Unmarshal(out, &reply); err != nil {
		return harnessElementReply{}, false
	}
	return reply, true
}

func takeWindowSnapshot(t *testing.T, bin, dataRoot string) harnessWindowSnapshotReply {
	t.Helper()
	out, err := harness(bin, dataRoot, "-o", "json", "rpc", "HarnessWindowSnapshot")
	if err != nil {
		t.Fatalf("HarnessWindowSnapshot: %v: %s", err, out)
	}
	var snap harnessWindowSnapshotReply
	if err := json.Unmarshal(out, &snap); err != nil {
		t.Fatalf("decode HarnessWindowSnapshot: %v: %s", err, out)
	}
	if len(snap.PNG) == 0 || snap.Width <= 0 || snap.Height <= 0 {
		t.Fatalf("invalid HarnessWindowSnapshot: png=%d bytes size=%dx%d", len(snap.PNG), snap.Width, snap.Height)
	}
	return snap
}

// unfadedClipIcons filters matches to icons strictly inside the clip's unfaded
// interior (below the 24px scroll-top-fade overlay and above the bottom edge).
func unfadedClipIcons(clip harnessRect, matches []harnessElementMatch) []harnessElementMatch {
	topSafe := clip.Y + 30
	bottomSafe := clip.Y + clip.H - 4
	out := make([]harnessElementMatch, 0, len(matches))
	for _, m := range matches {
		if !m.Visible || m.Clipped || m.Rect.W <= 0 || m.Rect.H <= 0 {
			continue
		}
		if m.Rect.Y < topSafe || m.Rect.Y+m.Rect.H > bottomSafe || strings.TrimSpace(m.AriaLabel) == "" {
			continue
		}
		out = append(out, m)
	}
	return out
}

func distinctKindCount(matches []harnessElementMatch) int {
	kinds := make(map[string]struct{}, len(matches))
	for _, m := range matches {
		kinds[m.AriaLabel] = struct{}{}
	}
	return len(kinds)
}

// measureVisibleIcons decodes snap.PNG and returns each visible icon's painted
// bounding box plus the horizontal device-pixel scale factor. Background color
// is the modal RGB inside each icon's scan rect so layout neighbors cannot
// skew foreground detection.
func measureVisibleIcons(t *testing.T, snap harnessWindowSnapshotReply, icons []harnessElementMatch) ([]iconBBox, float64) {
	t.Helper()
	img, _, err := image.Decode(bytes.NewReader(snap.PNG))
	if err != nil {
		t.Fatalf("decode snapshot PNG: %v", err)
	}
	bounds := img.Bounds()
	scaleX := float64(bounds.Dx()) / float64(snap.Width)
	scaleY := float64(bounds.Dy()) / float64(snap.Height)

	out := make([]iconBBox, 0, len(icons))
	for _, icon := range icons {
		x0 := max(bounds.Min.X, bounds.Min.X+int(math.Floor(float64(icon.Rect.X-1)*scaleX)))
		x1 := min(bounds.Max.X, bounds.Min.X+int(math.Ceil(float64(icon.Rect.X+icon.Rect.W+1)*scaleX)))
		y0 := max(bounds.Min.Y, bounds.Min.Y+int(math.Floor(float64(icon.Rect.Y-1)*scaleY)))
		y1 := min(bounds.Max.Y, bounds.Min.Y+int(math.Ceil(float64(icon.Rect.Y+icon.Rect.H+1)*scaleY)))
		if x1 <= x0 || y1 <= y0 {
			continue
		}
		bg := modalRGB(img, x0, y0, x1, y1)
		minX, maxX := x1, x0-1
		minY, maxY := y1, y0-1
		peakDelta := 0
		for y := y0; y < y1; y++ {
			for x := x0; x < x1; x++ {
				px := rgb8(img, x, y)
				delta := max(channelDelta(px[0], bg[0]), max(channelDelta(px[1], bg[1]), channelDelta(px[2], bg[2])))
				if delta > peakDelta {
					peakDelta = delta
				}
				if delta >= 35 {
					minX, maxX = min(minX, x), max(maxX, x)
					minY, maxY = min(minY, y), max(maxY, y)
				}
			}
		}
		w, h := 0, 0
		if maxX >= minX && maxY >= minY {
			w, h = maxX-minX+1, maxY-minY+1
		}
		out = append(out, iconBBox{
			label:     icon.AriaLabel,
			w:         w,
			h:         h,
			boxPixW:   float64(icon.Rect.W) * scaleX,
			bg:        bg,
			peakDelta: peakDelta,
		})
	}
	return out, scaleX
}

func modalRGB(img image.Image, x0, y0, x1, y1 int) [3]uint8 {
	counts := make(map[[3]uint8]int, 32)
	var best [3]uint8
	bestCount := 0
	for y := y0; y < y1; y++ {
		for x := x0; x < x1; x++ {
			px := rgb8(img, x, y)
			c := counts[px] + 1
			counts[px] = c
			if c > bestCount {
				best, bestCount = px, c
			}
		}
	}
	return best
}

func widestByKind(boxes []iconBBox) map[string]iconBBox {
	byKind := make(map[string]iconBBox, len(boxes))
	for _, box := range boxes {
		if prev, ok := byKind[box.label]; !ok || box.w > prev.w {
			byKind[box.label] = box
		}
	}
	return byKind
}

func rgb8(img image.Image, x, y int) [3]uint8 {
	r, g, b, _ := img.At(x, y).RGBA()
	return [3]uint8{uint8(r >> 8), uint8(g >> 8), uint8(b >> 8)}
}

func channelDelta(a, b uint8) int {
	if a > b {
		return int(a - b)
	}
	return int(b - a)
}
