//go:build darwin && cgo

package procrss

import (
	"errors"
	"os"
	"os/exec"
	"reflect"
	"testing"

	"golang.org/x/sys/unix"
)

type fakeDarwinReader struct {
	rows     []darwinProcess
	owners   map[int]int
	details  map[int]Process
	ownerErr error
}

func (f fakeDarwinReader) processes() ([]darwinProcess, error) { return f.rows, nil }
func (f fakeDarwinReader) responsible(pid int) (int, error) {
	if f.ownerErr != nil {
		return 0, f.ownerErr
	}
	return f.owners[pid], nil
}
func (f fakeDarwinReader) process(pid int, fallback string) (Process, error) {
	proc, ok := f.details[pid]
	if !ok {
		return Process{}, errors.New("gone")
	}
	if proc.Name == "" {
		proc.Name = fallback
	}
	return proc, nil
}

func TestSampleDarwinIncludesLaunchdParentedResponsibleWebKit(t *testing.T) {
	reader := fakeDarwinReader{
		rows: []darwinProcess{
			{pid: 1, ppid: 0, shortName: "launchd"},
			{pid: 100, ppid: 1, shortName: "agent-overflow"},
			{pid: 101, ppid: 100, shortName: "provider"},
			{pid: 200, ppid: 1, shortName: "com.apple.WebKit"},
			{pid: 300, ppid: 1, shortName: "com.apple.WebKit"},
		},
		owners: map[int]int{100: 100, 101: 100, 200: 100, 300: 300},
		details: map[int]Process{
			100: {PID: 100, Name: "agent-overflow", RSSBytes: 10},
			101: {PID: 101, Name: "provider", RSSBytes: 20},
			200: {PID: 200, Name: "com.apple.WebKit.WebContent", RSSBytes: 30, FootprintBytes: 25},
			300: {PID: 300, Name: "com.apple.WebKit.WebContent", RSSBytes: 40, FootprintBytes: 35},
		},
	}
	tree, err := sampleDarwin(reader, 100, func(name string) bool {
		return matchesAnyPrefix(name, DefaultWebviewPrefixes)
	}, DefaultWebviewPrefixes)
	if err != nil {
		t.Fatal(err)
	}
	if got := tree.Children; !reflect.DeepEqual(got, []Process{{PID: 200, Name: "com.apple.WebKit.WebContent", RSSBytes: 30, FootprintBytes: 25}}) {
		t.Fatalf("children = %#v", got)
	}
	if tree.TotalRSSBytes() != 40 {
		t.Fatalf("total = %d, want 40", tree.TotalRSSBytes())
	}
	if tree.ChildrenFootprintBytes != 25 {
		t.Fatalf("children footprint = %d, want 25", tree.ChildrenFootprintBytes)
	}
}

func TestSampleAllDarwinIncludesDescendantsAndResponsibleMembers(t *testing.T) {
	reader := fakeDarwinReader{
		rows: []darwinProcess{
			{pid: 100, ppid: 1, shortName: "agent-overflow"},
			{pid: 101, ppid: 100, shortName: "provider"},
			{pid: 102, ppid: 101, shortName: "git"},
			{pid: 150, ppid: 100, shortName: "Google Chrome"},
			{pid: 151, ppid: 1, shortName: "Google Chrome Hel"},
			{pid: 200, ppid: 1, shortName: "com.apple.WebKit"},
			{pid: 300, ppid: 1, shortName: "foreign"},
		},
		owners: map[int]int{100: 100, 101: 100, 102: 100, 150: 150, 151: 150, 200: 100, 300: 300},
		details: map[int]Process{
			100: {PID: 100, Name: "agent-overflow", RSSBytes: 10},
			101: {PID: 101, Name: "provider", RSSBytes: 20},
			102: {PID: 102, Name: "git", RSSBytes: 5},
			150: {PID: 150, Name: "Google Chrome", RSSBytes: 7},
			151: {PID: 151, Name: "Google Chrome Helper", RSSBytes: 8},
			200: {PID: 200, Name: "com.apple.WebKit.WebContent", RSSBytes: 30},
			300: {PID: 300, Name: "foreign", RSSBytes: 100},
		},
	}
	tree, err := sampleDarwin(reader, 100, func(string) bool { return true }, nil)
	if err != nil {
		t.Fatal(err)
	}
	got := make([]int, 0, len(tree.Children))
	for _, proc := range tree.Children {
		got = append(got, proc.PID)
	}
	if !reflect.DeepEqual(got, []int{101, 102, 150, 151, 200}) {
		t.Fatalf("pids = %v", got)
	}
	if tree.TotalRSSBytes() != 80 {
		t.Fatalf("total = %d, want 80", tree.TotalRSSBytes())
	}
}

func TestSampleDarwinFallsBackToDescendantsWithoutResponsibility(t *testing.T) {
	reader := fakeDarwinReader{
		rows: []darwinProcess{
			{pid: 100, ppid: 1, shortName: "agent-overflow"},
			{pid: 101, ppid: 100, shortName: "com.apple.WebKit"},
			{pid: 200, ppid: 1, shortName: "com.apple.WebKit"},
		},
		ownerErr: errors.New("unsupported"),
		details: map[int]Process{
			100: {PID: 100, Name: "agent-overflow", RSSBytes: 10},
			101: {PID: 101, Name: "com.apple.WebKit.WebContent", RSSBytes: 20},
			200: {PID: 200, Name: "com.apple.WebKit.WebContent", RSSBytes: 30},
		},
	}
	tree, err := sampleDarwin(reader, 100, func(name string) bool {
		return matchesAnyPrefix(name, DefaultWebviewPrefixes)
	}, DefaultWebviewPrefixes)
	if err != nil {
		t.Fatal(err)
	}
	if len(tree.Children) != 1 || tree.Children[0].PID != 101 {
		t.Fatalf("children = %#v", tree.Children)
	}
}

func TestDarwinNativeSamplerReadsCurrentProcess(t *testing.T) {
	tree, err := SampleAll(os.Getpid())
	if err != nil {
		t.Fatal(err)
	}
	if tree.Self.PID != os.Getpid() || tree.Self.RSSBytes == 0 || tree.Self.FootprintBytes == 0 {
		t.Fatalf("self = %#v", tree.Self)
	}
}

// The native walk reads a child's footprint and sums it, as the reference
// walk does.
func TestDarwinNativeSamplerReadsChildFootprint(t *testing.T) {
	child := exec.Command("/bin/sleep", "60")
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := child.Process.Kill(); err != nil {
			t.Errorf("kill child: %v", err)
		}
		_ = child.Wait() // reports the kill
	})
	tree, err := SampleAll(os.Getpid())
	if err != nil {
		t.Fatal(err)
	}
	var found *Process
	var sum uint64
	for i := range tree.Children {
		sum += tree.Children[i].FootprintBytes
		if tree.Children[i].PID == child.Process.Pid {
			found = &tree.Children[i]
		}
	}
	if found == nil || found.FootprintBytes == 0 {
		t.Fatalf("child %d footprint not read: %#v", child.Process.Pid, tree.Children)
	}
	if tree.ChildrenFootprintBytes != sum {
		t.Fatalf("children footprint = %d, want sum %d", tree.ChildrenFootprintBytes, sum)
	}
}

// FootprintBytes must be phys_footprint, not resident size: pages marked
// MADV_FREE_REUSABLE leave the footprint at once but stay resident until
// the OS reclaims them under memory pressure.
func TestDarwinFootprintDropsAfterReusableWhileRSSStays(t *testing.T) {
	const size = 32 << 20
	const moved = 24 << 20 // most of the mapping, tolerating other activity
	mem, err := unix.Mmap(-1, 0, size, unix.PROT_READ|unix.PROT_WRITE, unix.MAP_ANON|unix.MAP_PRIVATE)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := unix.Munmap(mem); err != nil {
			t.Errorf("munmap: %v", err)
		}
	})
	self := func() Process {
		t.Helper()
		tree, err := Sample(os.Getpid(), nil)
		if err != nil {
			t.Fatal(err)
		}
		return tree.Self
	}

	before := self()
	for i := 0; i < size; i += os.Getpagesize() {
		mem[i] = 1
	}
	touched := self()
	if touched.FootprintBytes < before.FootprintBytes+moved {
		t.Fatalf("footprint did not count the touched mapping: before=%d touched=%d", before.FootprintBytes, touched.FootprintBytes)
	}
	if err := unix.Madvise(mem, unix.MADV_FREE_REUSABLE); err != nil {
		t.Fatal(err)
	}
	reusable := self()
	if reusable.FootprintBytes+moved > touched.FootprintBytes {
		t.Fatalf("footprint did not drop after MADV_FREE_REUSABLE: touched=%d reusable=%d", touched.FootprintBytes, reusable.FootprintBytes)
	}
	// Under memory pressure the OS may reclaim the reusable pages at once,
	// and then RSS drops too and cannot tell the two readings apart.
	if reusable.RSSBytes+(size-moved) < touched.RSSBytes {
		t.Skipf("the OS reclaimed the reusable pages (RSS %d -> %d), so RSS and footprint cannot be told apart on this run", touched.RSSBytes, reusable.RSSBytes)
	}
}

func TestDarwinNativeMatchesReferenceSampler(t *testing.T) {
	pid := os.Getpid()
	nativeAll, err := SampleAll(pid)
	if err != nil {
		t.Fatal(err)
	}
	refAll, err := sampleDarwin(darwinProcessReader{}, pid, func(string) bool { return true }, nil)
	if err != nil {
		t.Fatal(err)
	}
	if nativeAll.Self.PID != refAll.Self.PID || nativeAll.Self.Name != refAll.Self.Name {
		t.Fatalf("self mismatch: native=%#v ref=%#v", nativeAll.Self, refAll.Self)
	}
	if len(nativeAll.Children) != len(refAll.Children) {
		t.Fatalf("children len mismatch: native=%d ref=%d", len(nativeAll.Children), len(refAll.Children))
	}
	for i := range nativeAll.Children {
		if nativeAll.Children[i].PID != refAll.Children[i].PID || nativeAll.Children[i].Name != refAll.Children[i].Name {
			t.Fatalf("child[%d] mismatch: native=%#v ref=%#v", i, nativeAll.Children[i], refAll.Children[i])
		}
	}

	nativeWeb, err := Sample(pid, DefaultWebviewPrefixes)
	if err != nil {
		t.Fatal(err)
	}
	refWeb, err := sampleDarwin(darwinProcessReader{}, pid, func(name string) bool {
		return matchesAnyPrefix(name, DefaultWebviewPrefixes)
	}, DefaultWebviewPrefixes)
	if err != nil {
		t.Fatal(err)
	}
	if len(nativeWeb.Children) != len(refWeb.Children) {
		t.Fatalf("filtered children len mismatch: native=%d ref=%d", len(nativeWeb.Children), len(refWeb.Children))
	}
}

func TestCouldMatchDarwinCommBytesParity(t *testing.T) {
	cases := []struct {
		comm     string
		prefixes []string
	}{
		{"com.apple.WebKit", DefaultWebviewPrefixes},
		{"com.apple.WebKit", []string{"com.apple.WebKit.WebContent"}},
		{"WebKitWebProcess", DefaultWebviewPrefixes},
		{"launchd", DefaultWebviewPrefixes},
		{"com.apple.WebKi", []string{"com.apple.WebKit.WebContent"}}, // 15 bytes (< 16), cannot be truncated prefix
		{"", DefaultWebviewPrefixes},
		{"com.apple.WebKit", []string{""}},
	}
	for _, tc := range cases {
		got := couldMatchDarwinCommBytes([]byte(tc.comm), tc.prefixes)
		want := couldMatchDarwinComm(tc.comm, tc.prefixes)
		if got != want {
			t.Errorf("comm=%q prefixes=%v: bytes=%v string=%v", tc.comm, tc.prefixes, got, want)
		}
	}
}
