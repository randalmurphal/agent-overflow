package browser

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"testing"
)

// assetDriver is a page whose inventory lists assets, each fetched as
// body.
type assetDriver struct {
	pageDriver
	assets []AssetInfo
	body   string
	// copying, when set, runs as an asset's bytes are about to be written.
	copying func()
}

func (d *assetDriver) AssetInventory(context.Context) (pageAssets, error) {
	return pageAssets{PageURL: "https://example.test/", Assets: d.assets}, nil
}

func (d *assetDriver) AssetFetcher(context.Context) (assetFetcher, error) {
	return func(string) (assetStream, error) {
		return assetStream{
			ContentType: "text/css",
			Copy: func(out io.Writer, _, _ int64) (int64, error) {
				if d.copying != nil {
					d.copying()
				}
				n, err := io.WriteString(out, d.body)
				return int64(n), err
			},
			Close: func() {},
		}, nil
	}, nil
}

// An asset named manifest.json is bundled under the next variant name: the
// bundle's manifest keeps its own name and the asset its bytes.
func TestAnAssetNamedLikeTheManifestKeepsItsBytes(t *testing.T) {
	m, engine := newLifecycleManager(t)
	access := m.Bind(Caller{ThreadID: "thread", Workspace: t.TempDir()})
	driver := &assetDriver{
		assets: []AssetInfo{{URL: "https://example.test/manifest.json", Kind: "stylesheet", Name: "manifest.json"}},
		body:   "the asset's own bytes",
	}
	engine.mu.Lock()
	engine.wrapDriver = func(inner pageDriver) pageDriver {
		driver.pageDriver = inner
		return driver
	}
	engine.mu.Unlock()
	page := mustOpen(t, m, access, "https://example.test/")
	listed, err := m.Assets(t.Context(), access, AssetOptions{PageID: PageID(page.ID), Action: "list"})
	if err != nil {
		t.Fatal(err)
	}
	inventory := listed.(AssetInventory)
	answered, err := m.Assets(t.Context(), access, AssetOptions{PageID: PageID(page.ID), Action: "bundle", InventoryID: inventory.ID, Kinds: []string{"stylesheet"}})
	if err != nil {
		t.Fatal(err)
	}
	bundle := answered.(AssetBundle)
	if len(bundle.Assets) != 1 {
		t.Fatalf("bundled %+v with failures %+v, want the one asset", bundle.Assets, bundle.Failures)
	}
	asset := bundle.Assets[0]
	if asset.Path == bundle.ManifestPath {
		t.Fatalf("the asset and the manifest share %s", asset.Path)
	}
	if got, err := os.ReadFile(asset.Path); err != nil || string(got) != driver.body {
		t.Fatalf("the asset holds %q, %v; want its own bytes", got, err)
	}
	manifest, err := os.ReadFile(bundle.ManifestPath)
	if err != nil {
		t.Fatal(err)
	}
	var decoded struct {
		Assets []BundledAsset `json:"assets"`
	}
	if err := json.Unmarshal(manifest, &decoded); err != nil || len(decoded.Assets) != 1 || !strings.HasSuffix(decoded.Assets[0].Path, "manifest-1.json") {
		t.Fatalf("the manifest reads %s, %v; want it to list the asset as manifest-1.json", manifest, err)
	}
}

// A page keeps at most maxRetainedInventories inventories and at most
// maxRetainedInventoryBytes of them, oldest evicted first; the newest is
// kept whatever its size.
func TestPageRetainsInventoriesWithinTheirBounds(t *testing.T) {
	p := newManagedPage(nil, Caller{})
	kept := func() []string {
		p.assetMu.Lock()
		defer p.assetMu.Unlock()
		ids := make([]string, 0, len(p.assetOrder))
		for _, r := range p.assetOrder {
			if _, ok := p.inventories[r.id]; !ok {
				t.Fatalf("order names %s, which the page no longer holds", r.id)
			}
			ids = append(ids, r.id)
		}
		if len(ids) != len(p.inventories) {
			t.Fatalf("the page holds %d inventories, its order %d", len(p.inventories), len(ids))
		}
		return ids
	}
	for i := range maxRetainedInventories + 2 {
		p.retainInventory(AssetInventory{ID: fmt.Sprint("small-", i)}, 1<<10)
	}
	if got := kept(); len(got) != maxRetainedInventories || got[0] != "small-2" {
		t.Fatalf("small inventories kept %v, want the newest %d", got, maxRetainedInventories)
	}
	// Two at the per-inventory cap fill the byte bound: only they remain.
	p.retainInventory(AssetInventory{ID: "large-0"}, maxAssetInventoryBytes)
	p.retainInventory(AssetInventory{ID: "large-1"}, maxAssetInventoryBytes)
	if got := kept(); !slices.Equal(got, []string{"large-0", "large-1"}) {
		t.Fatalf("after two cap-size inventories the page keeps %v", got)
	}
	p.retainInventory(AssetInventory{ID: "large-2"}, maxAssetInventoryBytes)
	if got := kept(); !slices.Equal(got, []string{"large-1", "large-2"}) {
		t.Fatalf("after a third cap-size inventory the page keeps %v", got)
	}
	p.assetMu.Lock()
	bytes := p.assetBytes
	p.assetMu.Unlock()
	if bytes != 2*maxAssetInventoryBytes {
		t.Fatalf("the page counts %d inventory bytes, want %d", bytes, 2*maxAssetInventoryBytes)
	}
	// One past the byte bound on its own is still kept.
	p.retainInventory(AssetInventory{ID: "huge"}, maxRetainedInventoryBytes+1)
	if got := kept(); !slices.Equal(got, []string{"huge"}) {
		t.Fatalf("an inventory past the byte bound left %v", got)
	}
}
