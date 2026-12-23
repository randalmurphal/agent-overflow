package browser

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"
)

const (
	maxAssetInventory      = 2000
	maxInlineSVGs          = 100
	maxInlineSVGBytes      = 32 << 10
	maxAssetBytes          = 128 << 20
	maxAssetBundleBytes    = 512 << 20
	maxAssetURLBytes       = 16 << 10
	maxAssetNameBytes      = 512
	maxAssetInventoryBytes = 8 << 20
	// maxRetainedInventories and maxRetainedInventoryBytes bound the
	// inventories a page keeps for a later bundle. The newest is always
	// kept; older ones go first.
	maxRetainedInventories    = 5
	maxRetainedInventoryBytes = 2 * maxAssetInventoryBytes
	maxAssetSources           = 20
	maxAssetScanElements      = maxNodeReferences
)

// retainedInventory is one kept inventory's id and encoded size.
type retainedInventory struct {
	id    string
	bytes int
}

func (s *AssetSource) UnmarshalJSON(data []byte) error {
	var wire struct {
		Kind     string `json:"kind"`
		NodeID   string `json:"nodeId"`
		Property string `json:"property"`
		Selector string `json:"selector"`
	}
	if err := json.Unmarshal(data, &wire); err != nil {
		return err
	}
	s.Kind, s.NodeID, s.Property, s.selector = wire.Kind, wire.NodeID, wire.Property, wire.Selector
	return nil
}

func (m *Manager) Assets(ctx context.Context, access Access, opts AssetOptions) (any, error) {
	if err := m.bound(access); err != nil {
		return nil, err
	}
	p, _, err := m.lookupOrSelectPage(ctx, access, opts.PageID)
	if err != nil {
		return nil, err
	}
	switch strings.ToLower(strings.TrimSpace(opts.Action)) {
	case "", "list":
		return m.listAssets(ctx, p)
	case "bundle":
		return m.bundleAssets(ctx, p, opts)
	default:
		return nil, fmt.Errorf("browser: asset action must be list or bundle")
	}
}

func (m *Manager) listAssets(ctx context.Context, p *managedPage) (AssetInventory, error) {
	if err := m.lockPageForOperation(ctx, p); err != nil {
		return AssetInventory{}, err
	}
	defer p.mu.Unlock()
	opCtx, cancel := operationContext(ctx, p.ctx, operationTimeout)
	defer cancel()
	raw, err := p.driver.AssetInventory(opCtx)
	if err != nil {
		return AssetInventory{}, err
	}
	seen := make(map[string]int, len(raw.Assets))
	nodeIDs := make(map[string]string)
	assets := make([]AssetInfo, 0, len(raw.Assets))
	summary := make(map[string]int)
	for _, asset := range raw.Assets {
		if asset.URL == "" {
			continue
		}
		key := asset.Kind + "\x00" + asset.URL
		index, exists := seen[key]
		if !exists && len(assets) >= maxAssetInventory {
			continue
		}
		for i := range asset.Sources {
			selector := asset.Sources[i].selector
			asset.Sources[i].selector = ""
			if selector != "" {
				id := nodeIDs[selector]
				if id == "" && len(nodeIDs) < maxNodeReferences {
					id = p.rememberNode(nodeReference{Selector: selector})
					nodeIDs[selector] = id
				}
				asset.Sources[i].NodeID = id
			}
		}
		if exists {
			assets[index].Sources = mergeAssetSources(assets[index].Sources, asset.Sources)
			continue
		}
		digest := sha256.Sum256([]byte(key))
		asset.ID = fmt.Sprintf("%x", digest[:12])
		asset.Name = safeArtifactName(asset.Name, asset.Kind)
		asset.Sources = mergeAssetSources(nil, asset.Sources)
		seen[key] = len(assets)
		assets = append(assets, asset)
		summary[asset.Kind]++
	}
	sort.Slice(assets, func(i, j int) bool {
		if assets[i].Kind == assets[j].Kind {
			return assets[i].URL < assets[j].URL
		}
		return assets[i].Kind < assets[j].Kind
	})
	for i := range raw.InlineSVGs {
		raw.InlineSVGs[i].Name = truncateUTF8(raw.InlineSVGs[i].Name, maxAssetNameBytes)
		raw.InlineSVGs[i].Markup = truncateUTF8(raw.InlineSVGs[i].Markup, maxInlineSVGBytes)
	}
	raw.PageURL = truncateUTF8(raw.PageURL, maxBrowserURLBytes)
	inventory := AssetInventory{ID: uuid.NewString(), PageURL: raw.PageURL, Assets: assets, InlineSVGs: raw.InlineSVGs, Summary: AssetSummary{ByKind: summary, TotalCount: len(assets), InlineSVGCount: len(raw.InlineSVGs)}}
	encoded, encodeErr := json.Marshal(inventory)
	if encodeErr != nil || len(encoded) > maxAssetInventoryBytes {
		return AssetInventory{}, fmt.Errorf("browser: asset inventory exceeds %d bytes", maxAssetInventoryBytes)
	}
	p.retainInventory(inventory, len(encoded))
	// The kept inventory holds the engine's addresses, which a bundle fetches.
	inventory.PageURL = p.fileAddress(inventory.PageURL)
	inventory.Assets = slices.Clone(inventory.Assets)
	for i := range inventory.Assets {
		inventory.Assets[i].URL = p.fileAddress(inventory.Assets[i].URL)
	}
	return inventory, nil
}

// retainInventory keeps inventory, of size encoded bytes, for a later
// bundle, evicting the oldest inventories past maxRetainedInventories or
// maxRetainedInventoryBytes.
func (p *managedPage) retainInventory(inventory AssetInventory, size int) {
	p.assetMu.Lock()
	defer p.assetMu.Unlock()
	p.inventories[inventory.ID] = inventory
	p.assetOrder = append(p.assetOrder, retainedInventory{id: inventory.ID, bytes: size})
	p.assetBytes += size
	for len(p.assetOrder) > 1 && (len(p.assetOrder) > maxRetainedInventories || p.assetBytes > maxRetainedInventoryBytes) {
		oldest := p.assetOrder[0]
		delete(p.inventories, oldest.id)
		p.assetBytes -= oldest.bytes
		p.assetOrder[0] = retainedInventory{}
		p.assetOrder = p.assetOrder[1:]
	}
}

func mergeAssetSources(existing, additions []AssetSource) []AssetSource {
	for _, addition := range additions {
		if len(existing) >= maxAssetSources {
			break
		}
		duplicate := false
		for _, current := range existing {
			if current.Kind == addition.Kind && current.NodeID == addition.NodeID && current.Property == addition.Property {
				duplicate = true
				break
			}
		}
		if !duplicate {
			existing = append(existing, addition)
		}
	}
	return existing
}

func (m *Manager) bundleAssets(ctx context.Context, p *managedPage, opts AssetOptions) (AssetBundle, error) {
	if len(opts.AssetIDs) > 200 || len(opts.Kinds) > 4 {
		return AssetBundle{}, fmt.Errorf("browser: asset bundle selection exceeds its limit")
	}
	p.assetMu.Lock()
	inventory, ok := p.inventories[strings.TrimSpace(opts.InventoryID)]
	p.assetMu.Unlock()
	if !ok {
		return AssetBundle{}, fmt.Errorf("browser: asset inventory not found or expired")
	}
	ids := make(map[string]bool, len(opts.AssetIDs))
	for _, id := range opts.AssetIDs {
		ids[id] = true
	}
	kinds := make(map[string]bool, len(opts.Kinds))
	for _, kind := range opts.Kinds {
		kind = strings.ToLower(strings.TrimSpace(kind))
		if kind != "font" && kind != "image" && kind != "stylesheet" && kind != "video" {
			return AssetBundle{}, fmt.Errorf("browser: unsupported bundle kind %q", kind)
		}
		kinds[kind] = true
	}
	if len(ids) == 0 && len(kinds) == 0 {
		return AssetBundle{}, fmt.Errorf("browser: bundle requires asset_ids or kinds")
	}
	available := make(map[string]bool, len(inventory.Assets))
	for _, asset := range inventory.Assets {
		available[asset.ID] = true
	}
	for id := range ids {
		if !available[id] {
			return AssetBundle{}, fmt.Errorf("browser: asset id %q is not in inventory", id)
		}
	}
	selected := make([]AssetInfo, 0)
	for _, asset := range inventory.Assets {
		if len(ids) > 0 && !ids[asset.ID] {
			continue
		}
		if len(kinds) > 0 && !kinds[asset.Kind] {
			continue
		}
		selected = append(selected, asset)
	}
	if len(selected) > 200 {
		return AssetBundle{}, fmt.Errorf("browser: asset bundle exceeds 200 files")
	}
	reservation, err := m.reserveArtifacts(maxAssetBundleBytes)
	if err != nil {
		return AssetBundle{}, err
	}
	var settledBytes int64
	defer func() { reservation.Settle(settledBytes) }()
	// Every file of the bundle is written in its directory held open in the
	// held artifact root (openArtifactDir), where the quota measures it.
	dir := filepath.Join(m.artifactRoot, "assets", uuid.NewString())
	held, err := m.openArtifactDir(dir)
	if err != nil {
		return AssetBundle{}, err
	}
	defer closeArtifactDir(held, dir)
	// The manifest's name is taken before any asset's, so an asset named
	// like it gets the next variant name (uniqueArtifactName).
	const manifestName = "manifest.json"
	manifestPath := filepath.Join(dir, manifestName)
	reserved, err := held.OpenFile(manifestName, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return AssetBundle{}, fmt.Errorf("browser: reserve the asset manifest: %w", err)
	}
	if err := reserved.Close(); err != nil {
		return AssetBundle{}, fmt.Errorf("browser: reserve the asset manifest: %w", err)
	}
	bundle := AssetBundle{DirectoryPath: dir, Assets: make([]BundledAsset, 0, len(selected)), Failures: make([]AssetFailure, 0)}
	started := time.Now()
	// total is the bundle's bytes; stranded the bytes of failed files that
	// could not be removed, which still hold the reservation, and
	// strandedNames those files.
	var total, stranded int64
	var strandedNames []string
	if err := p.mu.LockContext(ctx); err != nil {
		return AssetBundle{}, fmt.Errorf("browser: bundle assets: %w", err)
	}
	defer p.mu.Unlock()
	opCtx, cancel := operationContext(ctx, p.ctx, operationTimeout)
	defer cancel()
	fetch, err := p.driver.AssetFetcher(opCtx)
	if err != nil {
		return AssetBundle{}, err
	}
	for _, asset := range selected {
		source := asset.URL
		asset.URL = p.fileAddress(source)
		if !m.navigationAllowed(p.access, source) {
			bundle.Failures = append(bundle.Failures, AssetFailure{ID: asset.ID, Name: asset.Name, URL: asset.URL, Reason: "asset URL is outside browser navigation authority"})
			continue
		}
		stream, loadErr := fetch(source)
		if loadErr != nil {
			bundle.Failures = append(bundle.Failures, AssetFailure{ID: asset.ID, Name: asset.Name, URL: asset.URL, Reason: loadErr.Error()})
			continue
		}
		contentType := stream.ContentType
		name := safeArtifactName(asset.Name, asset.Kind)
		fileName, pathErr := uniqueArtifactName(held, name)
		if pathErr != nil {
			stream.Close()
			bundle.Failures = append(bundle.Failures, AssetFailure{ID: asset.ID, Name: name, URL: asset.URL, Reason: pathErr.Error(), ContentType: contentType})
			continue
		}
		path := filepath.Join(dir, fileName)
		file, fileErr := held.OpenFile(fileName, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if fileErr != nil {
			stream.Close()
			bundle.Failures = append(bundle.Failures, AssetFailure{ID: asset.ID, Name: name, URL: asset.URL, Reason: fileErr.Error(), ContentType: contentType})
			continue
		}
		written, copyErr := stream.Copy(file, maxAssetBytes, min(maxAssetBundleBytes-total-stranded, maxAssetBytes))
		closeErr := file.Close()
		stream.Close()
		if copyErr == nil {
			copyErr = closeErr
		}
		if copyErr != nil {
			if err := held.Remove(fileName); err != nil && !errors.Is(err, fs.ErrNotExist) {
				// The partial file stays on disk and is settled as kept.
				log.Printf("browser: remove the partial asset %s: %v", path, err)
				copyErr = fmt.Errorf("%w; its partial file %s could not be removed: %v", copyErr, path, err)
				stranded += written
				strandedNames = append(strandedNames, fileName)
				settledBytes += written
			}
			bundle.Failures = append(bundle.Failures, AssetFailure{ID: asset.ID, Name: name, URL: asset.URL, Reason: copyErr.Error(), ContentType: contentType})
			continue
		}
		total += written
		settledBytes += written
		bundle.Assets = append(bundle.Assets, BundledAsset{AssetInfo: asset, Path: path, ContentType: contentType})
	}
	manifest, err := json.MarshalIndent(map[string]any{"inventoryId": inventory.ID, "pageUrl": p.fileAddress(inventory.PageURL), "assets": bundle.Assets, "failures": bundle.Failures}, "", "  ")
	if err != nil {
		return AssetBundle{}, fmt.Errorf("browser: encode the asset manifest: %w", err)
	}
	if err := held.WriteFile(manifestName, append(manifest, '\n'), 0o600); err != nil {
		return AssetBundle{}, err
	}
	settledBytes += int64(len(manifest) + 1)
	bundle.ManifestPath = manifestPath
	// Every path the bundle hands out must name the file written, in the
	// folder held; when a name on the way to it was moved since it was
	// held, the bundle is not kept. The files it wrote go through the held
	// folder itself, a partial one that could not be removed before
	// included, and the bundle settles as the bytes that folder still
	// holds, or as written when they cannot be measured.
	if err := bundleNamesReach(held, bundle, manifestName); err != nil {
		wrote := append([]string{manifestName}, strandedNames...)
		for _, asset := range bundle.Assets {
			wrote = append(wrote, filepath.Base(asset.Path))
		}
		left, removeErr := m.removeHeldArtifacts(held, dir, wrote)
		if left >= 0 {
			settledBytes = left
		}
		return AssetBundle{}, errors.Join(err, removeErr)
	}
	bundle.Summary = map[string]any{"requestedCount": len(selected), "downloadedCount": len(bundle.Assets), "failedCount": len(bundle.Failures), "elapsedMs": time.Since(started).Milliseconds(), "bytes": total}
	return bundle, nil
}

// bundleNamesReach answers nil when the bundle's directory, manifest and
// asset paths each reach the file or folder written through held, the
// bundle's directory (nameReaches).
func bundleNamesReach(held *os.Root, bundle AssetBundle, manifestName string) error {
	reach := func(path, name string) error {
		written, err := held.Stat(name)
		if err != nil {
			return fmt.Errorf("browser: read the asset bundle's %s: %w", name, err)
		}
		return nameReaches(path, written)
	}
	if err := reach(bundle.DirectoryPath, "."); err != nil {
		return err
	}
	if err := reach(bundle.ManifestPath, manifestName); err != nil {
		return err
	}
	for _, asset := range bundle.Assets {
		if err := reach(asset.Path, filepath.Base(asset.Path)); err != nil {
			return err
		}
	}
	return nil
}

func assetInventoryExpression() string {
	return fmt.Sprintf(`(()=>{
const assets=[],assetCap=%d,resourceCap=%d,elementCap=%d;let budget=%d;
const path=el=>{if(el.id&&el.id.length<=256)return "#"+CSS.escape(el.id);const parts=[];for(let n=el;n&&n.nodeType===1&&parts.length<12;n=n.parentElement){let s=n.tagName.toLowerCase();if(n.parentElement){const same=[...n.parentElement.children].filter(x=>x.tagName===n.tagName);if(same.length>1)s+=":nth-of-type("+(same.indexOf(n)+1)+")"}parts.unshift(s)}return parts.join(">").slice(0,4096)};
const push=(url,kind,name,source)=>{if(assets.length>=assetCap||budget<=0)return;try{url=new URL(url,location.href).href}catch{return};if(url.length>%d)return;const assetName=String(name||url.split("/").pop()||kind).slice(0,%d),cost=4*(url.length+assetName.length+JSON.stringify(source).length)+64;if(cost>budget)return;budget-=cost;assets.push({id:"",url,kind,name:assetName,sources:[source]})};
for(const e of performance.getEntriesByType("resource").slice(0,resourceCap)){const t=e.initiatorType;push(e.name,t==="img"?"image":t==="css"?"stylesheet":t==="script"?"script":t==="video"?"video":t==="link"&&/\.(woff2?|ttf|otf)(\?|$)/i.test(e.name)?"font":"other","",{kind:"resource"})}
const attributed=document.querySelectorAll("img[src],source[src],video[src],audio[src],link[href],script[src]");
for(let i=0;i<Math.min(attributed.length,elementCap)&&assets.length<assetCap;i++){const el=attributed[i],attr=el.hasAttribute("href")?"href":"src",url=el.getAttribute(attr),tag=el.tagName.toLowerCase(),rel=el.getAttribute("rel")||"",as=el.getAttribute("as")||"",kind=tag==="img"||tag==="source"||as==="image"?"image":tag==="video"||tag==="audio"?"video":tag==="link"&&rel.includes("stylesheet")?"stylesheet":tag==="link"&&(rel.includes("font")||as==="font"||/\.(woff2?|ttf|otf)(\?|$)/i.test(url||""))?"font":tag==="script"?"script":"other";push(url,kind,el.getAttribute("download")||el.getAttribute("alt")||"",{kind:"attribute",property:attr,selector:path(el)})}
const styled=document.querySelectorAll("body *"),props=["backgroundImage","borderImageSource","listStyleImage","maskImage","webkitMaskImage","cursor","content"],urls=/url\(\s*(?:"([^"]*)"|'([^']*)'|([^)]*?))\s*\)/g;
for(let i=0;i<Math.min(styled.length,elementCap)&&assets.length<assetCap;i++){const el=styled[i],style=getComputedStyle(el),selector=path(el);for(const property of props){const value=style[property]||"";urls.lastIndex=0;for(let match;(match=urls.exec(value))&&assets.length<assetCap;)push(match[1]||match[2]||match[3],"image","",{kind:"computedStyle",property,selector})}}
const svgNodes=document.querySelectorAll("svg"),svgs=[];for(let i=0;i<Math.min(svgNodes.length,%d);i++){const svg=svgNodes[i];svgs.push({id:"svg-"+i,name:String(svg.getAttribute("aria-label")||svg.id||"inline-svg-"+(i+1)).slice(0,%d),markup:svg.outerHTML.slice(0,%d)})}
return {pageUrl:location.href.slice(0,%d),assets,inlineSvgs:svgs}})()`, maxAssetInventory*4, maxAssetInventory, maxAssetScanElements, maxAssetInventoryBytes/2, maxAssetURLBytes/4, maxAssetNameBytes/4, maxInlineSVGs, maxAssetNameBytes/4, maxInlineSVGBytes/4, maxBrowserURLBytes/4)
}
