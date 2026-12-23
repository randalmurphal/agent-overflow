//go:build darwin && cgo && !ios && !server && !nogui

#include "wkwebviewglue_darwin.h"

#import <Cocoa/Cocoa.h>
#import <WebKit/WebKit.h>
#import <objc/runtime.h>
#include <Block.h>
#include <math.h>
#include <stdlib.h>
#include <string.h>

// Callbacks implemented in Go (wkwebview_cgo_darwin.go).
extern void aoWKVEvalDone(uint64_t call_id, char *json, char *err);
extern void aoWKVSnapshotDone(uint64_t call_id, void *pixels, int width, int height,
                              int stride, char *err);
extern void aoWKVAllow(uint64_t page_id, uint64_t profile_id, void *decision, char *uri,
                       int download);
extern void aoWKVConsole(uint64_t page_id, char *payload);
extern void aoWKVPageInfo(uint64_t page_id, char *uri, char *title);
extern void aoWKVDocumentCommitted(uint64_t page_id);
extern void aoWKVPageLoading(uint64_t page_id, int loading);
extern void aoWKVPageClosed(uint64_t page_id, uint64_t popup_id, uint64_t profile_id);
extern void aoWKVPageCrashed(uint64_t page_id, uint64_t popup_id, uint64_t profile_id);
extern uint64_t aoWKVPopup(uint64_t opener_page_id, uint64_t opener_popup_id, uint64_t profile_id,
                           void *view, char *uri);
extern int aoWKVPagePresented(uint64_t page_id);
extern void aoWKVDownloadDestination(uint64_t profile_id, uint64_t page_id, uint64_t popup_id,
                                     uint64_t download_id, void *download, char *uri,
                                     char *suggested);
extern void aoWKVDownloadFinished(uint64_t download_id, double received, int state, char *path,
                                  char *error);
extern void aoWKVClearDone(uint64_t call_id, char *err);
extern int aoWKVKeyChord(uint64_t page_id, const char *key, int ctrl, int meta, int alt, int shift, int repeat,
                         int composing);
extern void aoWKVFindDone(uint64_t call_id, int found);

// The download states aoWKVDownloadFinished maps onto the Go seam's
// (driver_events.go): canceled is the completion of AO's cancel, and failed
// didFailWithError, which WebKit never sends for a cancel it was asked for.
#define AO_DL_COMPLETED 1
#define AO_DL_CANCELED 2
#define AO_DL_FAILED 3

// Association keys for WKDownload. Apple constructs WKDownload instances so we
// cannot subclass them; per-view state lives directly on AOWebView instead of
// boxing C scalars and structs into associated objects under MRC.
static const char kAODownloadIDKey;
static const char kAODownloadPageKey;
static const char kAODownloadPopupKey;
static const char kAODownloadProfileKey;
static const char kAODownloadPathKey;
static const char kAODownloadDecisionKey;
static const char kAODownloadFailedKey;
static int kAOObserverContext;

// AOViewGeometry holds one page view's logical viewport, placement generation,
// and in-flight full-document snapshot expansion as plain value fields. Storing
// these directly on AOWebView (rather than boxing NSRect/NSSize into NSValue
// associated objects) avoids heap allocations and makes MRC use-after-free on
// restore structurally impossible.
typedef struct {
  NSSize page_size;
  BOOL has_page_size;
  uint64_t placement_gen;
  uint64_t capture_depth;
  uint64_t capture_saved_gen;
  NSRect capture_saved_frame;
  BOOL has_capture_saved_frame;
} AOViewGeometry;

@interface AOWebView : WKWebView {
 @public
  uint64_t aoPageID;
  uint64_t aoOpenerID;
  uint64_t aoPopupID;
  uint64_t aoProfileID;
  int aoBackground;
  NSView *aoClip;
  AOViewGeometry aoGeometry;
}
@end

static AOWebView *ao_as_webview(id view) {
  return [view isKindOfClass:[AOWebView class]] ? (AOWebView *)view : nil;
}

// ao_take_associated_object detaches and returns a +1 retained object under
// MRC. Always retain BEFORE clearing the key to nil so an association-only
// owner does not deallocate the object before the caller reads it.
static id ao_take_associated_object(id object, const void *key, objc_AssociationPolicy clearPolicy) {
  id value = [objc_getAssociatedObject(object, key) retain];
  objc_setAssociatedObject(object, key, nil, clearPolicy);
  return value;
}

// ao_dup copies a UTF-8 string into malloc'd memory the Go half owns from that
// point on and releases through ao_wkv_free.
static char *ao_dup(NSString *text) {
  if (text == nil) {
    return NULL;
  }
  const char *utf8 = [text UTF8String];
  return utf8 == NULL ? NULL : strdup(utf8);
}

static uint64_t ao_number(id value) {
  return value == nil ? 0 : (uint64_t)[(NSNumber *)value unsignedLongLongValue];
}

static uint64_t ao_view_page_id(id view) {
  AOWebView *v = ao_as_webview(view);
  return v == nil ? 0 : v->aoPageID;
}

static uint64_t ao_view_profile_id(id view) {
  AOWebView *v = ao_as_webview(view);
  return v == nil ? 0 : v->aoProfileID;
}

// ao_view_popup_id is the number the Go side gave the view when WebKit
// created it as a popup, zero for any other view. It names the popup before
// and after the Manager adopts it.
static uint64_t ao_view_popup_id(id view) {
  AOWebView *v = ao_as_webview(view);
  return v == nil ? 0 : v->aoPopupID;
}

// ao_view_policy_page_id names the page whose navigation policy answers for
// view: its own once the Manager has adopted it, and before that, for a
// popup, the page that opened it (set when WebKit asks for the popup). Zero
// refuses.
static uint64_t ao_view_policy_page_id(id view) {
  AOWebView *v = ao_as_webview(view);
  if (v == nil) {
    return 0;
  }
  return v->aoPageID != 0 ? v->aoPageID : v->aoOpenerID;
}

// ---------------------------------------------------------------------------
// Accelerators: app chords pressed while the PAGE has keyboard focus.
//
// The SPA and a presented page are sibling views in one window, and AppKit
// has one first responder. Once the user clicks into page content, every key
// goes to WebKit — Cmd+W included, which WebKit does not handle and this app
// has no menu to catch. AOWebView is WKWebView with one addition: modifier
// chords are offered to Go first (aoWKVKeyChord, a synchronous set lookup),
// and a chord AO binds is swallowed here and dispatched by the SPA, which Go
// has made first responder by then (ao_wkv_focus_app). A bare
// Escape is offered too, with whether it repeats, and always reaches the
// page: Go only observes it. Plain typing never crosses; the page keeps
// every chord AO does not bind.
// ---------------------------------------------------------------------------

// ao_key_name spells an NSEvent's key the way KeyboardEvent.key does, which is
// the spelling keybindings are written in. nil for keys no chord is bound to.
static NSString *ao_key_name(NSEvent *event) {
  NSString *chars = [event charactersIgnoringModifiers];
  if ([chars length] == 0) {
    return nil;
  }
  unichar c = [chars characterAtIndex:0];
  switch (c) {
    case NSUpArrowFunctionKey: return @"arrowup";
    case NSDownArrowFunctionKey: return @"arrowdown";
    case NSLeftArrowFunctionKey: return @"arrowleft";
    case NSRightArrowFunctionKey: return @"arrowright";
    case NSHomeFunctionKey: return @"home";
    case NSEndFunctionKey: return @"end";
    case NSPageUpFunctionKey: return @"pageup";
    case NSPageDownFunctionKey: return @"pagedown";
    case NSDeleteFunctionKey: return @"delete";
    case NSInsertFunctionKey: return @"insert";
    case 0x7f: return @"backspace";
    case 0x0d: case 0x03: return @"enter";
    case 0x1b: return @"escape";
    case 0x09: case 0x19: return @"tab";
    default: break;
  }
  if (c >= NSF1FunctionKey && c <= NSF12FunctionKey) {
    return [NSString stringWithFormat:@"f%d", (int)(c - NSF1FunctionKey + 1)];
  }
  if (c < 0x20 || (c >= 0xF700 && c <= 0xF8FF)) {
    return nil;
  }
  return [chars lowercaseString];
}

// ao_claim_chord answers whether AO takes this key event. Only when the page
// view itself holds focus: -performKeyEquivalent: is walked over EVERY view in
// the window, and a chord typed into the SPA is the SPA's.
static BOOL ao_claim_chord(WKWebView *view, NSEvent *event) {
  if ([event type] != NSEventTypeKeyDown) {
    return NO;
  }
  NSResponder *responder = [[view window] firstResponder];
  if (![responder isKindOfClass:[NSView class]] || ![(NSView *)responder isDescendantOf:view]) {
    return NO;
  }
  NSEventModifierFlags flags = [event modifierFlags];
  int ctrl = (flags & NSEventModifierFlagControl) != 0;
  int meta = (flags & NSEventModifierFlagCommand) != 0;
  int alt = (flags & NSEventModifierFlagOption) != 0;
  int shift = (flags & NSEventModifierFlagShift) != 0;
  NSString *key = ao_key_name(event);
  if (key == nil) {
    return NO;
  }
  if (!ctrl && !meta && !alt && ![key isEqualToString:@"escape"]) {
    return NO;
  }
  int repeat = [event isARepeat] ? 1 : 0;
  // An Escape that cancels the responder's input method composition is the
  // composition's: the responder that gets the key says whether one runs.
  int composing = [responder respondsToSelector:@selector(hasMarkedText)] &&
                  [(id<NSTextInputClient>)responder hasMarkedText];
  return aoWKVKeyChord(ao_view_page_id(view), [key UTF8String], ctrl, meta, alt, shift, repeat,
                       composing) == 1;
}

@implementation AOWebView
- (instancetype)initWithFrame:(NSRect)frameRect
                configuration:(WKWebViewConfiguration *)configuration {
  self = [super initWithFrame:frameRect configuration:configuration];
  if (self != nil) {
    aoBackground = -1;
  }
  return self;
}

- (void)dealloc {
  [aoClip release];
  aoClip = nil;
  [super dealloc];
}

// Cmd and Ctrl chords arrive here, before any keyDown. Option-only chords do
// not, hence the second override.
- (BOOL)performKeyEquivalent:(NSEvent *)event {
  if (ao_claim_chord(self, event)) {
    return YES;
  }
  return [super performKeyEquivalent:event];
}

- (void)keyDown:(NSEvent *)event {
  if (ao_claim_chord(self, event)) {
    return;
  }
  [super keyDown:event];
}
@end

void ao_wkv_view_press_key(void *view, const char *key, int ctrl, int meta, int alt, int shift) {
  @autoreleasepool {
    WKWebView *v = (WKWebView *)view;
    NSWindow *window = v == nil ? nil : [v window];
    if (window == nil || key == NULL) {
      return;
    }
    NSString *chars = [NSString stringWithUTF8String:key];
    // Named keys travel as their function-key character so ao_key_name reads
    // them back by the same table a hardware key would hit.
    static NSDictionary<NSString *, NSString *> *named = nil;
    if (named == nil) {
      named = [@{
        @"enter" : @"\r", @"escape" : @"\x1b", @"tab" : @"\t", @"backspace" : @"\x7f",
        @"arrowup" : [NSString stringWithFormat:@"%C", (unichar)NSUpArrowFunctionKey],
        @"arrowdown" : [NSString stringWithFormat:@"%C", (unichar)NSDownArrowFunctionKey],
        @"arrowleft" : [NSString stringWithFormat:@"%C", (unichar)NSLeftArrowFunctionKey],
        @"arrowright" : [NSString stringWithFormat:@"%C", (unichar)NSRightArrowFunctionKey],
      } retain];
    }
    NSString *mapped = named[chars];
    if (mapped != nil) {
      chars = mapped;
    }
    NSEventModifierFlags flags = 0;
    if (ctrl) flags |= NSEventModifierFlagControl;
    if (meta) flags |= NSEventModifierFlagCommand;
    if (alt) flags |= NSEventModifierFlagOption;
    if (shift) flags |= NSEventModifierFlagShift;
    [window makeFirstResponder:v];
    NSEvent *event = [NSEvent keyEventWithType:NSEventTypeKeyDown
                                      location:NSZeroPoint
                                 modifierFlags:flags
                                     timestamp:[[NSProcessInfo processInfo] systemUptime]
                                  windowNumber:[window windowNumber]
                                       context:nil
                                    characters:chars
                   charactersIgnoringModifiers:chars
                                     isARepeat:NO
                                       keyCode:0];
    // The window's own dispatch: key equivalents are tried across the view
    // tree first, then keyDown on the first responder — the real path.
    [window sendEvent:event];
  }
}

// ---------------------------------------------------------------------------
// Host: the view tree AO owns inside the Wails window.
//
//   NSWindow
//   └── contentView (Wails' plain NSView)
//       ├── park view : 1x1, layer-masked, BELOW everything  (hidden pages)
//       ├── the Wails SPA WKWebView (unchanged, still live)
//       └── one clip view PER PRESENTED PAGE, ABOVE everything
//           └── that page: frame at the FITTED rect, bounds at its viewport
//
// A page's viewport is its BOUNDS size (ao_wkv_view_set_size), parked or
// presented. Presenting sets the frame to the fitted rect and keeps the bounds
// at the viewport, so AppKit draws the page scaled to fit and maps pointer
// input back through the same bounds transform. The pane never resizes a
// page; only the Manager's viewport does.
//
// Order matters: the park view is added beneath the existing subviews so the
// SPA paints over its 1px footprint and it can never take a click, and clip
// views are added on top so presented pages sit above the SPA.
//
// The clip views are per page because presentation is per THREAD: the Manager
// syncs one thread's pane at a time, so two threads with a visible pane each
// have a page presented at the same moment, at different rects. Anything
// shared between them (one container, one "the presented view" pointer) would
// let the second pane move or hide the first.
//
// Parking keeps every hidden page in the window: WebKit only guarantees layout
// and snapshots for a view that is IN a window, so a hidden page is clipped
// away inside the 1x1 park view instead of being unparented.
// ---------------------------------------------------------------------------

static NSView *ao_host = nil;
static NSView *ao_park = nil;
// The Wails SPA's own WKWebView, the view a claimed chord hands keyboard
// focus to (ao_wkv_focus_app). Retained like the host; a view the window
// dropped has no window and is not focused.
static WKWebView *ao_app_view = nil;

// ao_view_clip answers the container that crops one page, or nil for a page
// that has never been presented. A native view cannot be cropped by the DOM,
// so a pane scrolled half behind the sidebar is cropped HERE: the container
// takes the clip rect while the page view keeps the FULL rect's size inside
// it, because a page must not relayout just because part of it stopped being
// visible.
//
// The container lives on AOWebView, so it is per page (see the tree above) and
// dies with it — unlike ao_park, which is the process's one permanent host.
// Presented-ness is read off the same pair rather than from a static, which is
// what lets two threads present at once.
static NSView *ao_view_clip(NSView *view) {
  AOWebView *v = ao_as_webview(view);
  return v == nil ? nil : v->aoClip;
}

// The viewport a view lays out at before the Manager applies one. It is
// applied on page creation, so this only covers the moments in between.
#define AO_PAGE_DEFAULT_W 1280
#define AO_PAGE_DEFAULT_H 720

static NSSize ao_geometry_page_size(const AOViewGeometry *g) {
  if (g == NULL || !g->has_page_size) {
    return NSMakeSize(AO_PAGE_DEFAULT_W, AO_PAGE_DEFAULT_H);
  }
  return g->page_size;
}

// ao_page_size answers the page's viewport: the bounds size every placement
// keeps, whatever frame the view is drawn into.
static NSSize ao_page_size(NSView *view) {
  AOWebView *v = ao_as_webview(view);
  return v == nil ? NSMakeSize(AO_PAGE_DEFAULT_W, AO_PAGE_DEFAULT_H)
                  : ao_geometry_page_size(&v->aoGeometry);
}

// ao_capture_base_frame returns the view's real placement frame, ignoring any
// in-flight full-document snapshot expansion at the current placement
// generation.
static NSRect ao_capture_base_frame(NSView *view, const AOViewGeometry *g) {
  if (g != NULL && g->capture_depth > 0 && g->has_capture_saved_frame &&
      g->capture_saved_gen == g->placement_gen) {
    return g->capture_saved_frame;
  }
  return [view frame];
}

// ao_place_geometry puts a view at a frame and restores its viewport as the
// bounds, advancing placement_gen so any in-flight snapshot does not clobber
// the new placement on completion.
static void ao_place_geometry(NSView *view, AOViewGeometry *g, NSRect frame) {
  if (g != NULL) {
    g->placement_gen += 1;
  }
  [view setFrame:frame];
  [view setBoundsSize:ao_geometry_page_size(g)];
}

// ao_place puts a page view at a frame and restores its viewport as the bounds.
// setFrame: resets the bounds to the frame's size, so the bounds are set
// after it on every placement, not only when the scale changes.
static void ao_place(NSView *view, NSRect frame) {
  AOWebView *v = ao_as_webview(view);
  ao_place_geometry(view, v == nil ? NULL : &v->aoGeometry, frame);
}

int ao_wkv_on_main_thread(void) { return [NSThread isMainThread] ? 1 : 0; }

// The find's frame script (webkitFindFrameScript) and its isolated world,
// set once with the host.
static NSString *ao_find_frame_script = nil;
static NSString *ao_find_world = nil;

void ao_wkv_set_find_frame_script(const char *script, const char *world) {
  if (ao_find_frame_script == nil && script != NULL && world != NULL) {
    ao_find_frame_script = [[NSString alloc] initWithUTF8String:script];
    ao_find_world = [[NSString alloc] initWithUTF8String:world];
  }
}

// ao_add_find_frame_script installs the frame script in every frame of the
// controller's pages, in the find's world. A registration WebKit refuses
// leaves the frames without it: a cross-origin frame then keeps a match
// selected after find closes, and nothing else changes.
static void ao_add_find_frame_script(WKUserContentController *controller) {
  if (ao_find_frame_script == nil) {
    return;
  }
  @try {
    WKUserScript *frames = [[[WKUserScript alloc]
          initWithSource:ao_find_frame_script
           injectionTime:WKUserScriptInjectionTimeAtDocumentStart
        forMainFrameOnly:NO
          inContentWorld:[WKContentWorld worldWithName:ao_find_world]] autorelease];
    [controller addUserScript:frames];
  } @catch (NSException *refused) {
    NSLog(@"browser: the find frame script was not registered: %@", refused);
  }
}

int ao_wkv_host_attach(void *ns_window) {
  @autoreleasepool {
    if (ao_host != nil) {
      return 1;
    }
    NSWindow *window = (NSWindow *)ns_window;
    NSView *content = [window contentView];
    if (content == nil) {
      return 0;
    }
    NSView *park = [[NSView alloc] initWithFrame:NSMakeRect(0, 0, 1, 1)];
    [park setWantsLayer:YES];
    [[park layer] setMasksToBounds:YES];
    [park setAutoresizingMask:NSViewMaxXMargin | NSViewMaxYMargin];
    NSArray *existing = [content subviews];
    if ([existing count] > 0) {
      [content addSubview:park positioned:NSWindowBelow relativeTo:[existing objectAtIndex:0]];
    } else {
      [content addSubview:park];
    }
    // Both pointers outlive every page and are never released: they are the
    // process's one host, exactly like the Linux overlay.
    ao_host = [content retain];
    ao_park = park;
    // No page view has been added yet, so the content view's webview is
    // the SPA's.
    for (NSView *view in existing) {
      if ([view isKindOfClass:[WKWebView class]] && ![view isKindOfClass:[AOWebView class]]) {
        ao_app_view = [(WKWebView *)view retain];
        break;
      }
    }
    return 1;
  }
}

int ao_wkv_focus_app(void) {
  @autoreleasepool {
    WKWebView *app = ao_app_view;
    NSWindow *window = app == nil ? nil : [app window];
    if (window == nil) {
      return 0;
    }
    // A window that is not key keeps the responder for when it becomes key.
    return [window makeFirstResponder:app] ? 1 : 0;
  }
}

void ao_wkv_host_park(void *view, int slot) {
  @autoreleasepool {
    if (ao_park == nil || view == NULL) {
      return;
    }
    NSView *v = (NSView *)view;
    // Parked is drawn whole at scale 1 into the clip, at the page's own
    // viewport. Slots are stacked vertically so two parked pages never
    // overlap.
    NSSize page = ao_page_size(v);
    ao_place(v, NSMakeRect(0, (CGFloat)slot * (page.height + 10), page.width, page.height));
    [v setHidden:NO];
    if ([v superview] == ao_park) {
      return;
    }
    // Parking gives up the presented slot whether or not hide ran first: a
    // container emptied of its page must never keep painting the pane's
    // background colour over the SPA. A page that was never presented has no
    // container, and this is a message to nil.
    [ao_view_clip(v) setHidden:YES];
    ao_wkv_host_unpark(view);
    [ao_park addSubview:v];
  }
}

void ao_wkv_host_unpark(void *view) {
  @autoreleasepool {
    if (view == NULL) {
      return;
    }
    NSView *v = (NSView *)view;
    NSView *parent = [v superview];
    if (parent != nil &&
        (parent == ao_park || parent == ao_host || parent == ao_view_clip(v))) {
      [v removeFromSuperview];
    }
  }
}

// ao_bg_color turns a packed 0xRRGGBB into an NSColor. Negative means "no
// colour", which restores the engine default.
static NSColor *ao_bg_color(int bg) {
  if (bg < 0) {
    return nil;
  }
  return [NSColor colorWithSRGBRed:(CGFloat)((bg >> 16) & 0xFF) / 255.0
                             green:(CGFloat)((bg >> 8) & 0xFF) / 255.0
                              blue:(CGFloat)(bg & 0xFF) / 255.0
                             alpha:1.0];
}

// ao_clip_for answers one page's clipping container, creating it on first
// present and re-attaching it if it ever lost its superview. AOWebView owns
// it; ao_wkv_view_close takes it down, because a per-page view left in the
// host would both leak and keep painting.
static NSView *ao_clip_for(NSView *view) {
  AOWebView *v = ao_as_webview(view);
  if (ao_host == nil || v == nil) {
    return nil;
  }
  NSView *clip = v->aoClip;
  if (clip == nil) {
    clip = [[NSView alloc] initWithFrame:NSMakeRect(0, 0, 1, 1)];
    [clip setWantsLayer:YES];
    // The masked layer is what actually crops a WKWebView — the exact
    // mechanism the 1x1 park view has always used. clipsToBounds is asked for
    // as well because the macOS 14 SDK made it an explicit property that
    // defaults to NO, rather than behaviour implied by the view's geometry.
    [[clip layer] setMasksToBounds:YES];
    if (@available(macOS 14.0, *)) {
      [clip setClipsToBounds:YES];
    }
    // Hidden until the page is actually inside it: an empty container carrying
    // the page's base colour would paint over the SPA.
    [clip setHidden:YES];
    NSColor *base = ao_bg_color(v->aoBackground);
    [[clip layer] setBackgroundColor:base == nil ? NULL : [base CGColor]];
    v->aoClip = clip;
  }
  if ([clip superview] != ao_host) {
    [ao_host addSubview:clip positioned:NSWindowAbove relativeTo:nil];
  }
  return clip;
}

// ao_release_clip takes one page's container down for good. Called from
// ao_wkv_view_close AFTER the page view has been unparked out of it, so the
// container holds nothing: removing it from the host stops it painting and
// releasing our ivar reference frees it.
static void ao_release_clip(NSView *view) {
  AOWebView *v = ao_as_webview(view);
  if (v == nil || v->aoClip == nil) {
    return;
  }
  NSView *clip = v->aoClip;
  v->aoClip = nil;
  [clip removeFromSuperview];
  [clip release];
}

// ao_wkv_view_set_background paints the page's base colour (the Manager's
// pageBase: white under a document, the pane's colour under a blank tab)
// where the page has not drawn. Three surfaces need it: WKWebView's own
// under-page colour (what WebKit paints outside the drawn content) and both
// layers, because the web content arrives on a remote layer that can lag the
// view's own frame by a frame or two, and the clip container is the thing
// behind that gap. The colour is stored on the view, so a container present
// creates later takes it too (ao_clip_for).
void ao_wkv_view_set_background(void *view, int bg) {
  @autoreleasepool {
    AOWebView *v = ao_as_webview((id)view);
    if (v == nil) {
      return;
    }
    v->aoBackground = bg;
    NSColor *color = ao_bg_color(bg);
    CGColorRef cg = color == nil ? NULL : [color CGColor];
    [v setUnderPageBackgroundColor:color];
    if ([v layer] != nil) {
      [[v layer] setBackgroundColor:cg];
    }
    NSView *clip = v->aoClip;
    if ([clip layer] != nil) {
      [[clip layer] setBackgroundColor:cg];
    }
  }
}

// ao_snap_edge mirrors paneplace.SnapEdge in backing pixels: an edge given in
// host points lands on the nearest device pixel, halves going up, the same
// way on both sides of zero.
static CGFloat ao_snap_edge(CGFloat v, CGFloat backing) {
  if (!(backing > 0.0)) {
    backing = 1.0;
  }
  return floor(v * backing + 0.5) / backing;
}

int ao_wkv_host_present(void *view, int slot, double x, double y, double width, double height,
                        double clip_x, double clip_y, double clip_width, double clip_height,
                        double vw, double vh) {
  @autoreleasepool {
    if (ao_host == nil || view == NULL) {
      return 0;
    }
    NSView *v = (NSView *)view;
    NSView *clip = ao_clip_for(v);
    if (clip == nil) {
      return 0;
    }
    if ([v superview] != clip) {
      ao_wkv_host_unpark(view);
      [clip addSubview:v positioned:NSWindowAbove relativeTo:nil];
    }
    // A caller with no clip means "unclipped" (the Manager normalizes an
    // unclipped pane to clip == rect, and never presents an empty
    // intersection). Never crop everything away over a missing pair.
    if (!(clip_width > 0.0) || !(clip_height > 0.0)) {
      clip_x = x;
      clip_y = y;
      clip_width = width;
      clip_height = height;
    }
    NSRect bounds = [ao_host bounds];
    // CSS pixels -> host points by proportion (see header). The host view and
    // the SPA viewport cover the same window, so the ratio carries both the
    // backing scale and any webview zoom.
    CGFloat sx = (vw > 0.0 && bounds.size.width > 0.0)
                     ? bounds.size.width / (CGFloat)vw
                     : 1.0;
    CGFloat sy = (vh > 0.0 && bounds.size.height > 0.0)
                     ? bounds.size.height / (CGFloat)vh
                     : 1.0;
    // Both rects are in the SPA's TOP-LEFT coordinates, so fy / cy are
    // distances from the host's top edge and grow downwards. Every EDGE is
    // snapped to a backing pixel (paneplace.Layout's rule) and sizes are
    // right minus left, so the page never sits between device pixels and the
    // clip shares the page's edges exactly.
    NSWindow *window = [ao_host window];
    CGFloat backing = window != nil ? [window backingScaleFactor] : 1.0;
    CGFloat fl = ao_snap_edge((CGFloat)x * sx, backing);
    CGFloat ft = ao_snap_edge((CGFloat)y * sy, backing);
    CGFloat fr = ao_snap_edge((CGFloat)(x + width) * sx, backing);
    CGFloat fb = ao_snap_edge((CGFloat)(y + height) * sy, backing);
    CGFloat cl = MAX(ao_snap_edge((CGFloat)clip_x * sx, backing), fl);
    CGFloat ct = MAX(ao_snap_edge((CGFloat)clip_y * sy, backing), ft);
    CGFloat cr = MIN(ao_snap_edge((CGFloat)(clip_x + clip_width) * sx, backing), fr);
    CGFloat cb = MIN(ao_snap_edge((CGFloat)(clip_y + clip_height) * sy, backing), fb);
    if (!(cr > cl) || !(cb > ct)) {
      // No backing pixel of the page is left to show: the clip rounded away
      // at this scale (paneplace.Layout's rule). Hidden as a hide hides it,
      // parked so it keeps producing frames, never shown unclipped over the
      // pane.
      return ao_wkv_host_hide(view, slot);
    }
    CGFloat fx = fl;
    CGFloat fy = ft;
    CGFloat fw = fr - fl;
    CGFloat fh = fb - ft;
    CGFloat cx = cl;
    CGFloat cy = ct;
    CGFloat cw = cr - cl;
    CGFloat ch = cb - ct;
    // AppKit's content view is bottom-left unless it says otherwise, so the
    // flip is asked for rather than assumed. The container takes the clip
    // rect, exactly where the whole view used to go.
    CGFloat clipOriginY = [ao_host isFlipped] ? cy : bounds.size.height - (cy + ch);
    [clip setFrame:NSMakeRect(cx, clipOriginY, cw, ch)];
    // The page view's FRAME is the fitted rect, placed inside the container,
    // and ao_place keeps its BOUNDS at the viewport, which is the scale.
    // Horizontally the offset is just the one between the two left edges. The
    // derivation vertically, with H the host's height:
    //
    //   host NOT flipped (bottom-left, the AppKit default)
    //     view origin in host  = H - (fy + fh)
    //     clip origin in host  = H - (cy + ch)
    //     child y              = (H - (fy + fh)) - (H - (cy + ch))
    //                          = (cy + ch) - (fy + fh)
    //   host flipped (top-left), container still bottom-left
    //     distance from the clip's TOP to the view's top = fy - cy
    //     child y = ch - (fy - cy) - fh = (cy + ch) - (fy + fh)
    //
    // Both collapse to the same expression: the gap between the clip's bottom
    // edge and the rect's bottom edge. The container is a plain NSView we
    // allocate here, so it is never flipped — but it is asked anyway, for the
    // same reason the host is.
    CGFloat childY = [clip isFlipped] ? (fy - cy) : (cy + ch) - (fy + fh);
    ao_place(v, NSMakeRect(fx - cx, childY, fw, fh));
    [v setHidden:NO];
    [clip setHidden:NO];
    return 0;
  }
}

// ao_view_holds_focus answers whether the view's window has the view, or a
// view inside it, as its first responder.
static BOOL ao_view_holds_focus(NSView *view) {
  NSResponder *responder = [[view window] firstResponder];
  return [responder isKindOfClass:[NSView class]] && [(NSView *)responder isDescendantOf:view];
}

// ao_release_focus ends a page's hold on keyboard focus when the page stops
// being visible. A parked view stays in the window inside the 1x1 clip and
// would go on taking every key unseen; a view removed from its window leaves
// the window itself as first responder, so the keys reach nothing. Either
// way the focus goes to the SPA's webview, as a claimed chord's does
// (ao_wkv_focus_app).
static int ao_release_focus(BOOL held) {
  if (!held) {
    return 0;
  }
  return ao_wkv_focus_app() ? 1 : -1;
}

int ao_wkv_host_hide(void *view, int slot) {
  @autoreleasepool {
    if (view == NULL) {
      return 0;
    }
    BOOL held = ao_view_holds_focus((NSView *)view);
    // Only this page's container. The park moves the view out of it, and an
    // emptied container would otherwise keep painting the pane's background
    // colour over the SPA, while another thread's presented pane is left
    // exactly as it was.
    [ao_view_clip((NSView *)view) setHidden:YES];
    ao_wkv_host_park(view, slot);
    return ao_release_focus(held);
  }
}

int ao_wkv_view_focus_presented(void *view) {
  @autoreleasepool {
    if (!ao_wkv_host_presented(view)) {
      return -1;
    }
    NSView *v = (NSView *)view;
    NSWindow *window = [v window];
    if (window == nil) {
      return 0;
    }
    return [window makeFirstResponder:v] ? 1 : 0;
  }
}

int ao_wkv_host_presented(void *view) {
  @autoreleasepool {
    if (view == NULL) {
      return 0;
    }
    NSView *v = (NSView *)view;
    NSView *clip = ao_view_clip(v);
    // Presented IS the state present leaves behind: the page inside its own
    // showing container. Parking takes the view out of it and hiding hides the
    // container, so both answer 0 without any bookkeeping of their own.
    return (clip != nil && [v superview] == clip && ![clip isHidden] && ![v isHidden]) ? 1 : 0;
  }
}

// ---------------------------------------------------------------------------
// Delegates
//
// ONE shared delegate instance serves every view. Nothing per-page lives on it:
// a callback reads the page and profile ids off the web view itself, which is
// what keeps a popup whose configuration shares its opener's user content
// controller from reporting under the opener's identity.
// ---------------------------------------------------------------------------

@interface AOWebViewDelegate
    : NSObject <WKNavigationDelegate, WKUIDelegate, WKScriptMessageHandler>
@end

@interface AODownloadDelegate : NSObject <WKDownloadDelegate>
@end

static AOWebViewDelegate *ao_delegate(void) {
  static AOWebViewDelegate *shared = nil;
  static dispatch_once_t once;
  dispatch_once(&once, ^{
    shared = [[AOWebViewDelegate alloc] init];
  });
  return shared;
}

static id ao_download_delegate(void) {
  static AODownloadDelegate *shared = nil;
  static dispatch_once_t once;
  dispatch_once(&once, ^{
    shared = [[AODownloadDelegate alloc] init];
  });
  return shared;
}

static uint64_t ao_download_seq = 0;

// ao_attach_download stamps the three facts the download delegate needs onto the
// download itself: WKDownload exposes no route back to the store or the page,
// and its -webView is nil for a resumed one.
static void ao_attach_download(WKWebView *view, WKDownload *download) {
  uint64_t identifier = ++ao_download_seq;
  objc_setAssociatedObject(download, &kAODownloadIDKey, @(identifier),
                           OBJC_ASSOCIATION_RETAIN_NONATOMIC);
  objc_setAssociatedObject(download, &kAODownloadPageKey, @(ao_view_page_id(view)),
                           OBJC_ASSOCIATION_RETAIN_NONATOMIC);
  objc_setAssociatedObject(download, &kAODownloadPopupKey, @(ao_view_popup_id(view)),
                           OBJC_ASSOCIATION_RETAIN_NONATOMIC);
  objc_setAssociatedObject(download, &kAODownloadProfileKey, @(ao_view_profile_id(view)),
                           OBJC_ASSOCIATION_RETAIN_NONATOMIC);
  [download setDelegate:ao_download_delegate()];
}

// ao_response_is_attachment is whether the server asked for the response to be
// saved rather than shown. WebKit leaves that to the app, and would show one it
// can render, such as an image or a PDF.
static BOOL ao_response_is_attachment(NSURLResponse *response) {
  if (![response isKindOfClass:[NSHTTPURLResponse class]]) {
    return NO;
  }
  NSString *disposition =
      [(NSHTTPURLResponse *)response valueForHTTPHeaderField:@"Content-Disposition"];
  NSString *kind = [[[disposition componentsSeparatedByString:@";"] firstObject]
      stringByTrimmingCharactersInSet:[NSCharacterSet whitespaceCharacterSet]];
  return kind != nil && [kind caseInsensitiveCompare:@"attachment"] == NSOrderedSame;
}

@implementation AOWebViewDelegate

// ---- navigation authority ----

- (void)webView:(WKWebView *)webView
    decidePolicyForNavigationAction:(WKNavigationAction *)navigationAction
                    decisionHandler:(void (^)(WKNavigationActionPolicy))decisionHandler {
  NSURL *url = [[navigationAction request] URL];
  if (url == nil) {
    decisionHandler(WKNavigationActionPolicyCancel);
    return;
  }
  // The decision is DEFERRED, not answered here: navigation authority is the
  // Manager's, and asking it takes Manager locks. Blocking the main thread on a
  // Go lock is how the whole UI freezes behind one browser operation, so the
  // handler block is copied and finished from a goroutine.
  // An anchor with a `download` attribute is a download REQUEST, not a
  // navigation: WebKit only turns it into a WKDownload when the answer is
  // WKNavigationActionPolicyDownload, so the flag rides along with the
  // deferred decision and the Go side answers 2 for an allowed download.
  // A popup the Manager has not adopted has no page id yet; its opener's
  // policy answers for it, so the file policy is the same before and after
  // adoption.
  int download = [navigationAction shouldPerformDownload] ? 1 : 0;
  void (^held)(WKNavigationActionPolicy) = Block_copy(decisionHandler);
  aoWKVAllow(ao_view_policy_page_id(webView), ao_view_profile_id(webView), (void *)held,
             ao_dup([url absoluteString]), download);
}

- (void)webView:(WKWebView *)webView
    decidePolicyForNavigationResponse:(WKNavigationResponse *)navigationResponse
                      decisionHandler:(void (^)(WKNavigationResponsePolicy))decisionHandler {
  if (![navigationResponse canShowMIMEType] ||
      ao_response_is_attachment([navigationResponse response])) {
    decisionHandler(WKNavigationResponsePolicyDownload);
    return;
  }
  decisionHandler(WKNavigationResponsePolicyAllow);
}

- (void)webView:(WKWebView *)webView
      navigationAction:(WKNavigationAction *)navigationAction
     didBecomeDownload:(WKDownload *)download {
  ao_attach_download(webView, download);
}

- (void)webView:(WKWebView *)webView
      navigationResponse:(WKNavigationResponse *)navigationResponse
       didBecomeDownload:(WKDownload *)download {
  ao_attach_download(webView, download);
}

// ---- page identity ----

// Called when the main frame starts receiving a new document's content
// (WKNavigationDelegate.h, webView:didCommitNavigation:). A same-document
// navigation (a fragment, the History API) changes the URL without a
// navigation commit, so this is the document signal.
- (void)webView:(WKWebView *)webView didCommitNavigation:(WKNavigation *)navigation {
  (void)navigation;
  aoWKVDocumentCommitted(ao_view_page_id(webView));
}

- (void)observeValueForKeyPath:(NSString *)keyPath
                      ofObject:(id)object
                        change:(NSDictionary *)change
                       context:(void *)context {
  if (context != &kAOObserverContext) {
    [super observeValueForKeyPath:keyPath ofObject:object change:change context:context];
    return;
  }
  WKWebView *view = (WKWebView *)object;
  if ([keyPath isEqualToString:@"loading"]) {
    // WKWebView.loading is the view's own answer, read when it changes.
    aoWKVPageLoading(ao_view_page_id(view), [view isLoading] ? 1 : 0);
    return;
  }
  aoWKVPageInfo(ao_view_page_id(view), ao_dup([[view URL] absoluteString]), ao_dup([view title]));
}

// ---- popups ----

- (WKWebView *)webView:(WKWebView *)webView
    createWebViewWithConfiguration:(WKWebViewConfiguration *)configuration
               forNavigationAction:(WKNavigationAction *)navigationAction
                    windowFeatures:(WKWindowFeatures *)windowFeatures {
  // The configuration WebKit hands over carries the opener's data store and
  // process, which is what makes the popup part of the same workspace profile.
  // It is never replaced.
  AOWebView *popup = [[AOWebView alloc] initWithFrame:NSMakeRect(0, 0, 1280, 800)
                                        configuration:configuration];
  // The popup starts loading as soon as this returns, before the Manager can
  // adopt it, so every navigation in it is checked from the first one. It is
  // stamped with its opener's page id and profile id: the opener's policy
  // answers its requests until adoption, and a download it starts before then
  // reaches the Go side naming the popup by its popup number, which the
  // Manager parks until the popup's fate lists it. The UI
  // delegate is set now too: a popup can open its own as its first document
  // parses, before adoption, and names this view by its popup number until
  // then. Its dialogs and pickers are refused while it has no page id
  // (aoWKVPagePresented answers no), as a hidden page's are.
  popup->aoOpenerID = ao_view_policy_page_id(webView);
  popup->aoProfileID = ao_view_profile_id(webView);
  [popup setNavigationDelegate:ao_delegate()];
  [popup setUIDelegate:ao_delegate()];
  NSURL *url = [[navigationAction request] URL];
  // Held (the +1 from -alloc) until the Manager adopts or discards it. WebKit
  // does not retain the view it is handed back.
  uint64_t popup_id = aoWKVPopup(ao_view_page_id(webView), ao_view_popup_id(webView),
                                 ao_view_profile_id(webView), popup, ao_dup([url absoluteString]));
  // A download the popup starts names it by this (ao_attach_download).
  popup->aoPopupID = popup_id;
  return popup;
}

// A popup can close itself or lose its process before the Manager adopts it,
// while its page id is still zero: it names itself by its popup number
// until then.
- (void)webViewDidClose:(WKWebView *)webView {
  aoWKVPageClosed(ao_view_page_id(webView), ao_view_popup_id(webView),
                  ao_view_profile_id(webView));
}

// WKNavigationDelegate.h: the view's web content process ended while the
// view lives on, showing nothing.
- (void)webViewWebContentProcessDidTerminate:(WKWebView *)webView {
  aoWKVPageCrashed(ao_view_page_id(webView), ao_view_popup_id(webView),
                   ao_view_profile_id(webView));
}

// ---- dialogs ----
//
// WKWebView ships no dialogs of its own: an unimplemented delegate method makes
// the JavaScript call return immediately. So the hidden-page answer (dismiss,
// which is what the CDP driver does) and the presented-page answer (a real
// panel, which is what a user looking at the page expects) are both spelled
// out here.

- (void)webView:(WKWebView *)webView
    runJavaScriptAlertPanelWithMessage:(NSString *)message
                      initiatedByFrame:(WKFrameInfo *)frame
                     completionHandler:(void (^)(void))completionHandler {
  if (!aoWKVPagePresented(ao_view_page_id(webView))) {
    completionHandler();
    return;
  }
  NSAlert *alert = [[[NSAlert alloc] init] autorelease];
  [alert setMessageText:message == nil ? @"" : message];
  [alert addButtonWithTitle:@"OK"];
  NSWindow *window = [webView window];
  void (^held)(void) = Block_copy(completionHandler);
  if (window == nil) {
    [alert runModal];
    held();
    Block_release(held);
    return;
  }
  [alert beginSheetModalForWindow:window
                completionHandler:^(NSModalResponse response) {
                  (void)response;
                  held();
                  Block_release(held);
                }];
}

- (void)webView:(WKWebView *)webView
    runJavaScriptConfirmPanelWithMessage:(NSString *)message
                        initiatedByFrame:(WKFrameInfo *)frame
                       completionHandler:(void (^)(BOOL))completionHandler {
  if (!aoWKVPagePresented(ao_view_page_id(webView))) {
    completionHandler(NO);
    return;
  }
  NSAlert *alert = [[[NSAlert alloc] init] autorelease];
  [alert setMessageText:message == nil ? @"" : message];
  [alert addButtonWithTitle:@"OK"];
  [alert addButtonWithTitle:@"Cancel"];
  NSWindow *window = [webView window];
  void (^held)(BOOL) = Block_copy(completionHandler);
  if (window == nil) {
    held([alert runModal] == NSAlertFirstButtonReturn);
    Block_release(held);
    return;
  }
  [alert beginSheetModalForWindow:window
                completionHandler:^(NSModalResponse response) {
                  held(response == NSAlertFirstButtonReturn);
                  Block_release(held);
                }];
}

- (void)webView:(WKWebView *)webView
    runJavaScriptTextInputPanelWithPrompt:(NSString *)prompt
                              defaultText:(NSString *)defaultText
                         initiatedByFrame:(WKFrameInfo *)frame
                        completionHandler:(void (^)(NSString *))completionHandler {
  if (!aoWKVPagePresented(ao_view_page_id(webView))) {
    completionHandler(nil);
    return;
  }
  NSAlert *alert = [[[NSAlert alloc] init] autorelease];
  [alert setMessageText:prompt == nil ? @"" : prompt];
  [alert addButtonWithTitle:@"OK"];
  [alert addButtonWithTitle:@"Cancel"];
  NSTextField *input =
      [[[NSTextField alloc] initWithFrame:NSMakeRect(0, 0, 260, 24)] autorelease];
  [input setStringValue:defaultText == nil ? @"" : defaultText];
  [alert setAccessoryView:input];
  NSWindow *window = [webView window];
  void (^held)(NSString *) = Block_copy(completionHandler);
  if (window == nil) {
    NSModalResponse response = [alert runModal];
    held(response == NSAlertFirstButtonReturn ? [input stringValue] : nil);
    Block_release(held);
    return;
  }
  [alert beginSheetModalForWindow:window
                completionHandler:^(NSModalResponse response) {
                  held(response == NSAlertFirstButtonReturn ? [input stringValue] : nil);
                  Block_release(held);
                }];
}

// ---- file chooser ----
//
// A hidden agent page has nobody to answer a picker, so it is refused. A
// presented page gets the real NSOpenPanel — WKWebView has no built-in one, so
// not implementing this method would leave the file input inert instead.

- (void)webView:(WKWebView *)webView
    runOpenPanelWithParameters:(WKOpenPanelParameters *)parameters
              initiatedByFrame:(WKFrameInfo *)frame
             completionHandler:(void (^)(NSArray<NSURL *> *))completionHandler {
  if (!aoWKVPagePresented(ao_view_page_id(webView))) {
    completionHandler(nil);
    return;
  }
  NSOpenPanel *panel = [NSOpenPanel openPanel];
  [panel setAllowsMultipleSelection:[parameters allowsMultipleSelection]];
  [panel setCanChooseFiles:YES];
  [panel setCanChooseDirectories:NO];
  void (^held)(NSArray<NSURL *> *) = Block_copy(completionHandler);
  void (^done)(NSModalResponse) = ^(NSModalResponse response) {
    held(response == NSModalResponseOK ? [panel URLs] : nil);
    Block_release(held);
  };
  NSWindow *window = [webView window];
  if (window == nil) {
    [panel beginWithCompletionHandler:done];
  } else {
    [panel beginSheetModalForWindow:window completionHandler:done];
  }
}

// ---- console ----

- (void)userContentController:(WKUserContentController *)controller
      didReceiveScriptMessage:(WKScriptMessage *)message {
  if (![[message body] isKindOfClass:[NSString class]]) {
    return;
  }
  WKWebView *view = [message webView];
  if (view == nil) {
    return;
  }
  uint64_t page_id = ao_view_page_id(view);
  if (page_id == 0) {
    return;
  }
  aoWKVConsole(page_id, ao_dup((NSString *)[message body]));
}

@end

@implementation AODownloadDelegate

- (void)download:(WKDownload *)download
    decideDestinationUsingResponse:(NSURLResponse *)response
                 suggestedFilename:(NSString *)suggestedFilename
                 completionHandler:(void (^)(NSURL *))completionHandler {
  // The download is written to the staged file the Go side names for it (the
  // app's staging directory in the user's Downloads folder) and nowhere else;
  // with none, a nil destination cancels it before a byte is written. Naming
  // the file is file system work, so the handler is kept and called on a
  // later turn of this thread (ao_wkv_download_decide).
  objc_setAssociatedObject(download, &kAODownloadDecisionKey, completionHandler,
                           OBJC_ASSOCIATION_COPY_NONATOMIC);
  // The Go side owns the download from here until it releases it
  // (ao_wkv_download_release), so a cancel arriving after the page closed
  // cannot reach a freed object. A download that fails before this is never
  // the Go side's, and WebKit frees it.
  [download retain];
  NSURL *url = [[download originalRequest] URL];
  aoWKVDownloadDestination(ao_number(objc_getAssociatedObject(download, &kAODownloadProfileKey)),
                           ao_number(objc_getAssociatedObject(download, &kAODownloadPageKey)),
                           ao_number(objc_getAssociatedObject(download, &kAODownloadPopupKey)),
                           ao_number(objc_getAssociatedObject(download, &kAODownloadIDKey)),
                           download, ao_dup([url absoluteString]), ao_dup(suggestedFilename));
}

- (void)downloadDidFinish:(WKDownload *)download {
  NSString *path = objc_getAssociatedObject(download, &kAODownloadPathKey);
  aoWKVDownloadFinished(ao_number(objc_getAssociatedObject(download, &kAODownloadIDKey)),
                        (double)[[download progress] completedUnitCount], AO_DL_COMPLETED,
                        ao_dup(path), NULL);
}

- (void)download:(WKDownload *)download
    didFailWithError:(NSError *)error
          resumeData:(NSData *)resumeData {
  objc_setAssociatedObject(download, &kAODownloadFailedKey, @YES, OBJC_ASSOCIATION_RETAIN_NONATOMIC);
  aoWKVDownloadFinished(ao_number(objc_getAssociatedObject(download, &kAODownloadIDKey)),
                        (double)[[download progress] completedUnitCount], AO_DL_FAILED, NULL,
                        error ? ao_dup([error localizedDescription]) : NULL);
}

@end

void ao_wkv_policy_finish(void *decision, int verdict) {
  @autoreleasepool {
    if (decision == NULL) {
      return;
    }
    void (^held)(WKNavigationActionPolicy) = (void (^)(WKNavigationActionPolicy))decision;
    WKNavigationActionPolicy policy = WKNavigationActionPolicyCancel;
    if (verdict == AO_POLICY_ALLOW) {
      policy = WKNavigationActionPolicyAllow;
    } else if (verdict == AO_POLICY_DOWNLOAD) {
      policy = WKNavigationActionPolicyDownload;
    }
    held(policy);
    Block_release(held);
  }
}

void ao_wkv_free(void *pointer) { free(pointer); }

// ---------------------------------------------------------------------------
// Website data store
// ---------------------------------------------------------------------------

void *ao_wkv_store_new(const char *identifier_uuid, int ephemeral) {
  @autoreleasepool {
    if (!ephemeral && identifier_uuid != NULL) {
      if (@available(macOS 14.0, *)) {
        NSUUID *identifier =
            [[[NSUUID alloc] initWithUUIDString:[NSString stringWithUTF8String:identifier_uuid]]
                autorelease];
        if (identifier != nil) {
          WKWebsiteDataStore *store = [WKWebsiteDataStore dataStoreForIdentifier:identifier];
          if (store != nil) {
            return [store retain];
          }
        }
      }
    }
    // Everything else — the site-data setting off, or a macOS with no API for a
    // per-workspace persistent store — is in-memory only, which is the honest
    // meaning of "this engine cannot persist that here".
    return [[WKWebsiteDataStore nonPersistentDataStore] retain];
  }
}

void ao_wkv_store_free(void *store) {
  @autoreleasepool {
    if (store != NULL) {
      [(WKWebsiteDataStore *)store release];
    }
  }
}

// ao_clear_all_data_stores is the macOS 14+ body of ao_wkv_clear_data. It is a
// separate API_AVAILABLE function because the work happens inside nested block
// literals: annotating the function is how the whole nested body inherits the
// availability context rather than depending on how far an `if (@available)`
// reaches into a block.
//
// The Manager calls this only after closeBrowser, so no page, profile, or live
// store exists — which matters, because a data store still in use is the one
// thing removal refuses.
API_AVAILABLE(macos(14.0))
static void ao_clear_all_data_stores(uint64_t call_id) {
  [WKWebsiteDataStore fetchAllDataStoreIdentifiers:^(NSArray<NSUUID *> *identifiers) {
    NSUInteger total = [identifiers count];
    if (total == 0) {
      // No stores is a cleared engine, not a failure.
      aoWKVClearDone(call_id, NULL);
      return;
    }
    // One outcome string per finished removal, "" for success: the tally and
    // the failure list are then the same object and no __block counter is
    // needed (a __block object is not retained by the blocks that capture it,
    // which is the MRC trap this shape avoids). Owned by the +1 from -alloc
    // and released by the last tally turn; every block capturing it retains it
    // until then.
    NSMutableArray<NSString *> *outcomes = [[NSMutableArray alloc] init];
    for (NSUUID *identifier in identifiers) {
      [WKWebsiteDataStore
          removeDataStoreForIdentifier:identifier
                     completionHandler:^(NSError *error) {
                       NSString *outcome = error == nil ? @"" : [error localizedDescription];
                       // Hopped onto the main queue so the tally is
                       // single-threaded whichever queue WebKit answered on,
                       // and so aoWKVClearDone lands on the same thread every
                       // other //export in this file does. The Go side is
                       // bounded by its own deadline, so a run loop that never
                       // drains this is a timeout, never a parked goroutine.
                       dispatch_async(dispatch_get_main_queue(), ^{
                         [outcomes addObject:outcome == nil ? @"" : outcome];
                         if ([outcomes count] < total) {
                           return;
                         }
                         NSMutableArray<NSString *> *failures = [NSMutableArray array];
                         for (NSString *reported in outcomes) {
                           if ([reported length] > 0) {
                             [failures addObject:reported];
                           }
                         }
                         // Joined raw; wkClearSiteDataFailure owns the shape of
                         // the sentence a human reads.
                         char *text = [failures count] == 0
                                          ? NULL
                                          : ao_dup([failures componentsJoinedByString:@"\n"]);
                         [outcomes release];
                         aoWKVClearDone(call_id, text);
                       });
                     }];
    }
  }];
}

void ao_wkv_clear_data(uint64_t call_id) {
  @autoreleasepool {
    if (@available(macOS 14.0, *)) {
      ao_clear_all_data_stores(call_id);
      return;
    }
    // Below macOS 14 every workspace ran on +nonPersistentDataStore
    // (ao_wkv_store_new above), so no persistent site data was ever written and
    // there is nothing to remove. Zero identifiers is success.
    aoWKVClearDone(call_id, NULL);
  }
}

// ---------------------------------------------------------------------------
// View
// ---------------------------------------------------------------------------

static void ao_connect_view(AOWebView *view, uint64_t page_id, uint64_t profile_id,
                            const char *user_script, const char *console_handler) {
  view->aoPageID = page_id;
  view->aoProfileID = profile_id;

  WKUserContentController *controller = [[view configuration] userContentController];
  if (controller != nil && console_handler != NULL) {
    NSString *name = [NSString stringWithUTF8String:console_handler];
    // A popup's configuration may already carry the opener's controller, and
    // adding a handler name twice raises NSInvalidArgumentException. Removing
    // first would leave a window in which the opener's live page posts into
    // nothing, so the duplicate is caught instead: the handler being added is
    // the same shared object. Any other exception is logged.
    @try {
      [controller addScriptMessageHandler:ao_delegate() name:name];
    } @catch (NSException *refused) {
      if (![[refused name] isEqualToString:NSInvalidArgumentException]) {
        NSLog(@"browser: the console handler was not registered: %@: %@", [refused name],
              [refused reason]);
      }
    }
    // The same controller may already carry the opener's script; adding it
    // again would double every console entry the opener reports.
    if (user_script != NULL && [[controller userScripts] count] == 0) {
      WKUserScript *script = [[[WKUserScript alloc]
             initWithSource:[NSString stringWithUTF8String:user_script]
              injectionTime:WKUserScriptInjectionTimeAtDocumentStart
           forMainFrameOnly:NO] autorelease];
      [controller addUserScript:script];
      ao_add_find_frame_script(controller);
    }
  }

  [view setNavigationDelegate:ao_delegate()];
  [view setUIDelegate:ao_delegate()];
  // Title and URL change without a navigation on any single-page app, so both
  // are observed rather than read off the navigation callbacks.
  [view addObserver:ao_delegate()
         forKeyPath:@"title"
            options:NSKeyValueObservingOptionNew
            context:&kAOObserverContext];
  [view addObserver:ao_delegate()
         forKeyPath:@"URL"
            options:NSKeyValueObservingOptionNew
            context:&kAOObserverContext];
  [view addObserver:ao_delegate()
         forKeyPath:@"loading"
            options:NSKeyValueObservingOptionNew
            context:&kAOObserverContext];
  // Spec §7: macOS devtools are Safari's Develop menu against an inspectable
  // view, not an in-app inspector.
  if (@available(macOS 13.3, *)) {
    [view setInspectable:YES];
  }
}

void *ao_wkv_view_new(void *store, uint64_t page_id, uint64_t profile_id,
                      const char *user_script, const char *console_handler) {
  @autoreleasepool {
    WKWebViewConfiguration *configuration = [[[WKWebViewConfiguration alloc] init] autorelease];
    if (store != NULL) {
      [configuration setWebsiteDataStore:(WKWebsiteDataStore *)store];
    }
    [[configuration preferences] setJavaScriptCanOpenWindowsAutomatically:YES];
    if (@available(macOS 12.3, *)) {
      // Keep media confined to the browser pane rather than letting a site
      // fullscreen the host window outside AO's pane chrome.
      [[configuration preferences] setElementFullscreenEnabled:NO];
    }
    WKUserContentController *controller = [[[WKUserContentController alloc] init] autorelease];
    [configuration setUserContentController:controller];
    AOWebView *view = [[AOWebView alloc] initWithFrame:NSMakeRect(0, 0, 1280, 800)
                                         configuration:configuration];
    if (view == nil) {
      return NULL;
    }
    ao_connect_view(view, page_id, profile_id, user_script, console_handler);
    return view;
  }
}

void ao_wkv_view_adopt(void *view, uint64_t page_id, uint64_t profile_id,
                       const char *user_script, const char *console_handler) {
  @autoreleasepool {
    AOWebView *v = ao_as_webview((id)view);
    if (v != nil) {
      ao_connect_view(v, page_id, profile_id, user_script, console_handler);
      // The popup's URL and title changed unobserved until now: report them
      // as they are, so its tab starts from them.
      aoWKVPageInfo(page_id, ao_dup([[v URL] absoluteString]), ao_dup([v title]));
    }
  }
}

int ao_wkv_view_close(void *view) {
  @autoreleasepool {
    if (view == NULL) {
      return 0;
    }
    AOWebView *v = ao_as_webview((id)view);
    if (v == nil) {
      return 0;
    }
    BOOL held = ao_view_holds_focus(v);
    ao_wkv_host_unpark(view);
    // Unpark first, then the container: it holds nothing by that point, so
    // dropping the ivar releases it for good. A per-page view left in the
    // host would keep painting the pane's background over the SPA and
    // accumulate one leaked view per page ever presented.
    ao_release_clip((NSView *)v);
    [v stopLoading];
    [v setNavigationDelegate:nil];
    [v setUIDelegate:nil];
    // An observer left registered on a deallocating object is a hard crash, and
    // a view that never reached ao_connect_view has none: removing one that is
    // not registered raises NSRangeException, which is expected here. Any
    // other exception is logged.
    @try {
      [v removeObserver:ao_delegate() forKeyPath:@"title" context:&kAOObserverContext];
      [v removeObserver:ao_delegate() forKeyPath:@"URL" context:&kAOObserverContext];
      [v removeObserver:ao_delegate() forKeyPath:@"loading" context:&kAOObserverContext];
    } @catch (NSException *refused) {
      if (![[refused name] isEqualToString:NSRangeException]) {
        NSLog(@"browser: the page's observers were not removed: %@: %@", [refused name],
              [refused reason]);
      }
    }
    v->aoPageID = 0;
    [v release];
    return ao_release_focus(held);
  }
}

static void ao_set_page_size(NSView *v, AOViewGeometry *g, BOOL presented, int width, int height) {
  NSSize page = NSMakeSize((CGFloat)width, (CGFloat)height);
  g->page_size = page;
  g->has_page_size = YES;
  NSRect frame = ao_capture_base_frame(v, g);
  if (presented) {
    // Presented: the frame is the fitted rect the Manager placed and stays
    // put until the next placement carries the new scale; only the layout
    // size changes here.
    ao_place_geometry(v, g, frame);
    return;
  }
  frame.size = page;
  ao_place_geometry(v, g, frame);
}

void ao_wkv_view_set_size(void *view, int width, int height) {
  @autoreleasepool {
    AOWebView *v = ao_as_webview((id)view);
    if (v == nil || width <= 0 || height <= 0) {
      return;
    }
    ao_set_page_size(v, &v->aoGeometry, ao_wkv_host_presented(view) == 1, width, height);
  }
}

void ao_wkv_view_get_size(void *view, int *width, int *height) {
  @autoreleasepool {
    if (view == NULL) {
      return;
    }
    NSSize page = ao_page_size((NSView *)view);
    if (width != NULL) {
      *width = (int)page.width;
    }
    if (height != NULL) {
      *height = (int)page.height;
    }
  }
}

void ao_wkv_view_load_uri(void *view, const char *uri) {
  @autoreleasepool {
    if (view == NULL || uri == NULL) {
      return;
    }
    NSURL *url = [NSURL URLWithString:[NSString stringWithUTF8String:uri]];
    if (url == nil) {
      return;
    }
    [(WKWebView *)view loadRequest:[NSURLRequest requestWithURL:url]];
  }
}

void ao_wkv_view_load_file(void *view, const char *path, const char *read_access_dir) {
  @autoreleasepool {
    if (view == NULL || path == NULL || read_access_dir == NULL) {
      return;
    }
    NSURL *file = [NSURL fileURLWithPath:[NSString stringWithUTF8String:path]];
    NSURL *root = [NSURL fileURLWithPath:[NSString stringWithUTF8String:read_access_dir]
                             isDirectory:YES];
    [(WKWebView *)view loadFileURL:file allowingReadAccessToURL:root];
  }
}

// action: 0 back, 1 forward, 2 reload, 3 stop.
void ao_wkv_view_history(void *view, int action) {
  @autoreleasepool {
    if (view == NULL) {
      return;
    }
    WKWebView *v = (WKWebView *)view;
    switch (action) {
      case 0:
        [v goBack];
        break;
      case 1:
        [v goForward];
        break;
      case 2:
        [v reload];
        break;
      default:
        [v stopLoading];
        break;
    }
  }
}

int ao_wkv_view_is_loading(void *view) {
  @autoreleasepool {
    return (view != NULL && [(WKWebView *)view isLoading]) ? 1 : 0;
  }
}

int ao_wkv_view_can_go(void *view, int forward) {
  @autoreleasepool {
    if (view == NULL) {
      return 0;
    }
    WKWebView *v = (WKWebView *)view;
    return (forward ? [v canGoForward] : [v canGoBack]) ? 1 : 0;
  }
}

// ---------------------------------------------------------------------------
// Find
// ---------------------------------------------------------------------------

// ao_wkv_view_find is -[WKWebView findString:withConfiguration:
// completionHandler:] (WKWebView.h, macOS 11): a case-insensitive, wrapping
// search from the current selection that selects the match it finds.
// WKFindResult carries only matchFound (WKFindResult.h).
void ao_wkv_view_find(void *view, const char *text, int backwards, uint64_t call_id) {
  @autoreleasepool {
    NSString *string = text != NULL ? [NSString stringWithUTF8String:text] : nil;
    if (view == NULL || string == nil) {
      aoWKVFindDone(call_id, -1);
      return;
    }
    WKFindConfiguration *configuration = [[[WKFindConfiguration alloc] init] autorelease];
    configuration.backwards = backwards ? YES : NO;
    configuration.caseSensitive = NO;
    configuration.wraps = YES;
    [(WKWebView *)view findString:string
                withConfiguration:configuration
                completionHandler:^(WKFindResult *result) {
                  aoWKVFindDone(call_id, result.matchFound ? 1 : 0);
                }];
  }
}

// ---------------------------------------------------------------------------
// Evaluation
// ---------------------------------------------------------------------------

void ao_wkv_view_eval(void *view, const char *body, const char *world, uint64_t call_id) {
  @autoreleasepool {
    if (view == NULL || body == NULL) {
      aoWKVEvalDone(call_id, NULL, strdup("browser: the page is gone"));
      return;
    }
    // A named world is isolated from the page's scripts; NULL is the page's.
    WKContentWorld *contentWorld =
        world == NULL ? [WKContentWorld pageWorld]
                      : [WKContentWorld worldWithName:[NSString stringWithUTF8String:world]];
    // -callAsyncJavaScript: takes an async FUNCTION BODY and awaits its
    // return value, which is exactly what WebKitGTK's
    // webkit_web_view_call_async_javascript_function does. -evaluateJavaScript
    // would hand back an unresolved promise instead.
    [(WKWebView *)view callAsyncJavaScript:[NSString stringWithUTF8String:body]
                                 arguments:nil
                                   inFrame:nil
                            inContentWorld:contentWorld
                         completionHandler:^(id result, NSError *error) {
                           if (error != nil) {
                             // localizedDescription is the same sentence for
                             // every throw ("A JavaScript exception occurred");
                             // the page's own "Name: message" rides userInfo,
                             // and it is what the caller, including the Go
                             // side's SyntaxError retry, needs to see.
                             NSString *message = [[error userInfo]
                                 objectForKey:@"WKJavaScriptExceptionMessage"];
                             if (![message isKindOfClass:[NSString class]] ||
                                 [message length] == 0) {
                               message = [error localizedDescription];
                             }
                             aoWKVEvalDone(call_id, NULL, ao_dup(message));
                             return;
                           }
                           if (result == nil) {
                             // undefined: an absent result, the same thing CDP
                             // reports for a void expression.
                             aoWKVEvalDone(call_id, NULL, NULL);
                             return;
                           }
                           // NSJSONSerialization throws, which ends the app
                           // here, on what JSON cannot spell, such as a
                           // non-finite number or a date; the check also
                           // refuses a cycle. The array admits a top-level
                           // string or number.
                           if (![NSJSONSerialization isValidJSONObject:@[ result ]]) {
                             aoWKVEvalDone(call_id, NULL,
                                           strdup("browser: result is not JSON-encodable"));
                             return;
                           }
                           NSError *encodeError = nil;
                           NSData *data = [NSJSONSerialization
                               dataWithJSONObject:result
                                          options:NSJSONWritingFragmentsAllowed
                                            error:&encodeError];
                           if (data == nil) {
                             aoWKVEvalDone(call_id, NULL,
                                           strdup("browser: result is not JSON-encodable"));
                             return;
                           }
                           NSString *json = [[[NSString alloc]
                               initWithData:data
                                   encoding:NSUTF8StringEncoding] autorelease];
                           aoWKVEvalDone(call_id, ao_dup(json), NULL);
                         }];
  }
}

// ---------------------------------------------------------------------------
// Snapshot
// ---------------------------------------------------------------------------

// ao_snapshot_deliver normalizes whatever WebKit rendered to ONE image pixel per
// CSS pixel, premultiplied BGRA — the same buffer shape the GTK engine hands
// over, so webkitimage.go decodes and crops both without knowing which engine
// produced them. Clip rects arrive in page coordinates, so a backing-scaled
// image would crop at the wrong place; HiDPI crispness is deliberately traded
// for that.
static void ao_snapshot_deliver(uint64_t call_id, NSImage *image, int width, int height) {
  CGImageRef cg = image == nil ? NULL : [image CGImageForProposedRect:NULL context:nil hints:nil];
  if (cg == NULL || width <= 0 || height <= 0) {
    aoWKVSnapshotDone(call_id, NULL, 0, 0, 0, strdup("browser: screenshot returned no pixels"));
    return;
  }
  size_t stride = (size_t)width * 4;
  void *pixels = calloc(stride, (size_t)height);
  if (pixels == NULL) {
    aoWKVSnapshotDone(call_id, NULL, 0, 0, 0, strdup("browser: screenshot allocation failed"));
    return;
  }
  CGColorSpaceRef space = CGColorSpaceCreateDeviceRGB();
  CGContextRef ctx = CGBitmapContextCreate(pixels, (size_t)width, (size_t)height, 8, stride, space,
                                           kCGImageAlphaPremultipliedFirst |
                                               kCGBitmapByteOrder32Little);
  CGColorSpaceRelease(space);
  if (ctx == NULL) {
    free(pixels);
    aoWKVSnapshotDone(call_id, NULL, 0, 0, 0, strdup("browser: screenshot context failed"));
    return;
  }
  // No CTM flip: CGContextDrawImage into a bitmap context already writes the
  // image top-down (row 0 is the top row), which is what webkitimage.go and the
  // clip math expect; a flip here would invert every screenshot.
  CGContextDrawImage(ctx, CGRectMake(0, 0, (CGFloat)width, (CGFloat)height), cg);
  CGContextRelease(ctx);
  aoWKVSnapshotDone(call_id, pixels, width, height, (int)stride, NULL);
}

void ao_wkv_capture_frame(double frame_x, double frame_y, double frame_w, double frame_h,
                          double page_w, double page_h, double target_w, double target_h,
                          int presented, int flipped,
                          double *out_x, double *out_y, double *out_w, double *out_h) {
  if (!presented) {
    *out_x = frame_x;
    *out_y = frame_y;
    *out_w = target_w;
    *out_h = target_h;
    return;
  }
  double sx = page_w > 0.0 ? frame_w / page_w : 1.0;
  double sy = page_h > 0.0 ? frame_h / page_h : 1.0;
  double new_w = target_w * sx;
  double new_h = target_h * sy;
  double new_y = flipped ? frame_y : (frame_y + frame_h) - new_h;
  *out_x = frame_x;
  *out_y = new_y;
  *out_w = new_w;
  *out_h = new_h;
}

static BOOL ao_capture_begin(NSView *v, AOViewGeometry *g, NSView *clip, int presented,
                             int width, int height) {
  NSSize page = ao_geometry_page_size(g);
  NSSize currentBounds = [v bounds].size;
  if (width == (int)currentBounds.width && height == (int)currentBounds.height) {
    return NO;
  }
  NSRect baseFrame;
  if (g->capture_depth > 0 && g->has_capture_saved_frame &&
      g->capture_saved_gen == g->placement_gen) {
    baseFrame = g->capture_saved_frame;
  } else {
    baseFrame = [v frame];
    g->capture_saved_frame = baseFrame;
    g->capture_saved_gen = g->placement_gen;
    g->has_capture_saved_frame = YES;
  }
  g->capture_depth += 1;
  int flipped = (clip != nil && [clip isFlipped]) ? 1 : 0;
  double fx = 0, fy = 0, fw = 0, fh = 0;
  ao_wkv_capture_frame(baseFrame.origin.x, baseFrame.origin.y, baseFrame.size.width,
                       baseFrame.size.height, page.width, page.height, (double)width,
                       (double)height, presented, flipped, &fx, &fy, &fw, &fh);
  [v setFrame:NSMakeRect((CGFloat)fx, (CGFloat)fy, (CGFloat)fw, (CGFloat)fh)];
  [v setBoundsSize:NSMakeSize((CGFloat)width, (CGFloat)height)];
  return YES;
}

static void ao_capture_end(NSView *v, AOViewGeometry *g, BOOL alive) {
  if (g->capture_depth > 0) {
    g->capture_depth -= 1;
  }
  if (g->capture_depth > 0) {
    return;
  }
  BOOL hasSaved = g->has_capture_saved_frame;
  NSRect savedFrame = g->capture_saved_frame;
  uint64_t savedGen = g->capture_saved_gen;
  g->has_capture_saved_frame = NO;
  g->capture_saved_frame = NSZeroRect;
  g->capture_saved_gen = 0;
  if (hasSaved && alive && g->placement_gen == savedGen) {
    [v setFrame:savedFrame];
    [v setBoundsSize:ao_geometry_page_size(g)];
  }
}

void ao_wkv_exercise_capture_restore(int mode, double *out_x, double *out_y, double *out_w,
                                     double *out_h, double *out_bw, double *out_bh) {
  NSView *clip = nil;
  NSView *v = nil;
  AOViewGeometry geom = {0};
  static const char kAOTestAssocKey;
  @autoreleasepool {
    clip = [[NSView alloc] initWithFrame:NSMakeRect(0, 0, 800, 600)];
    v = [[NSView alloc] initWithFrame:NSMakeRect(10, 20, 640, 360)];
    geom.page_size = NSMakeSize(1280, 720);
    geom.has_page_size = YES;
    [clip addSubview:v];
    ao_place_geometry(v, &geom, NSMakeRect(10, 20, 640, 360));
    ao_capture_begin(v, &geom, clip, 1, 1280, 2400);
    // Also exercise ao_take_associated_object across a drained pool (the MRC
    // handoff used by WKDownload) so NSZombieEnabled=YES checks both paths.
    objc_setAssociatedObject(v, &kAOTestAssocKey, [NSValue valueWithRect:NSMakeRect(1, 2, 3, 4)],
                             OBJC_ASSOCIATION_RETAIN_NONATOMIC);
  }
  if (mode == 1) {
    @autoreleasepool {
      ao_capture_begin(v, &geom, clip, 1, 1280, 3000);
    }
    @autoreleasepool {
      ao_capture_end(v, &geom, YES);
    }
  } else if (mode == 2) {
    @autoreleasepool {
      ao_place_geometry(v, &geom, NSMakeRect(0, 0, 800, 600));
    }
  } else if (mode == 3) {
    @autoreleasepool {
      ao_set_page_size(v, &geom, YES, 1000, 600);
    }
  }
  @autoreleasepool {
    NSValue *taken =
        ao_take_associated_object(v, &kAOTestAssocKey, OBJC_ASSOCIATION_RETAIN_NONATOMIC);
    (void)[taken rectValue];
    [taken release];
    ao_capture_end(v, &geom, YES);
    NSRect f = [v frame];
    NSSize b = [v bounds].size;
    if (out_x) *out_x = (double)f.origin.x;
    if (out_y) *out_y = (double)f.origin.y;
    if (out_w) *out_w = (double)f.size.width;
    if (out_h) *out_h = (double)f.size.height;
    if (out_bw) *out_bw = (double)b.width;
    if (out_bh) *out_bh = (double)b.height;
    [v removeFromSuperview];
    [v release];
    [clip release];
  }
}

void ao_wkv_view_snapshot(void *view, int target_width, int target_height, uint64_t call_id) {
  @autoreleasepool {
    AOWebView *v = ao_as_webview((id)view);
    if (v == nil) {
      aoWKVSnapshotDone(call_id, NULL, 0, 0, 0, strdup("browser: the page is gone"));
      return;
    }
    NSSize page = ao_geometry_page_size(&v->aoGeometry);
    int width = target_width > 0 ? target_width : (int)page.width;
    int height = target_height > 0 ? target_height : (int)page.height;
    BOOL resized =
        ao_capture_begin(v, &v->aoGeometry, v->aoClip, ao_wkv_host_presented(view), width, height);
    WKSnapshotConfiguration *config = [[[WKSnapshotConfiguration alloc] init] autorelease];
    [config setAfterScreenUpdates:YES];
    [config setSnapshotWidth:@(width)];
    // Under MRC, capturing capturedView in the block has the block runtime
    // retain it when WebKit copies the block and release it when the block is
    // destroyed, even if the completion handler is never invoked.
    AOWebView *capturedView = resized ? v : nil;
    [v takeSnapshotWithConfiguration:config
                   completionHandler:^(NSImage *image, NSError *error) {
                     @autoreleasepool {
                       if (capturedView != nil) {
                         ao_capture_end(capturedView, &capturedView->aoGeometry,
                                        capturedView->aoPageID != 0);
                       }
                       if (error != nil) {
                         aoWKVSnapshotDone(call_id, NULL, 0, 0, 0,
                                           ao_dup([error localizedDescription]));
                         return;
                       }
                       ao_snapshot_deliver(call_id, image, width, height);
                     }
                   }];
  }
}

// ---------------------------------------------------------------------------
// Downloads
// ---------------------------------------------------------------------------

void ao_wkv_download_cancel(void *download) {
  @autoreleasepool {
    if (download == NULL) {
      return;
    }
    // WebKit reports a cancel it was asked for to neither downloadDidFinish
    // nor didFailWithError, so the cancel's completion is its terminal
    // report, through the same export: that releases the record and stops
    // the progress poller once (wkProfile.releaseDownload), and settles the
    // download. A download not registered with a profile is a lookup miss
    // there.
    WKDownload *target = (WKDownload *)download;
    uint64_t identifier = ao_number(objc_getAssociatedObject(target, &kAODownloadIDKey));
    double received = (double)[[target progress] completedUnitCount];
    [target cancel:^(NSData *resumeData) {
      aoWKVDownloadFinished(identifier, received, AO_DL_CANCELED, NULL, NULL);
    }];
  }
}

int ao_wkv_download_decide(void *download, const char *path) {
  @autoreleasepool {
    WKDownload *target = (WKDownload *)download;
    void (^decide)(NSURL *) =
        ao_take_associated_object(target, &kAODownloadDecisionKey, OBJC_ASSOCIATION_COPY_NONATOMIC);
    if (decide == nil) {
      return 0;
    }
    int live = objc_getAssociatedObject(target, &kAODownloadFailedKey) == nil;
    NSURL *destination = nil;
    if (live && path != NULL) {
      NSString *staged = [NSString stringWithUTF8String:path];
      objc_setAssociatedObject(target, &kAODownloadPathKey, staged,
                               OBJC_ASSOCIATION_RETAIN_NONATOMIC);
      destination = [NSURL fileURLWithPath:staged];
    }
    decide(destination);
    [decide release];
    return live;
  }
}

void ao_wkv_download_release(void *download) {
  @autoreleasepool {
    if (download != NULL) {
      [(id)download release];
    }
  }
}

double ao_wkv_download_received(void *download) {
  @autoreleasepool {
    if (download == NULL) {
      return 0;
    }
    return (double)[[(WKDownload *)download progress] completedUnitCount];
  }
}

double ao_wkv_download_total(void *download) {
  @autoreleasepool {
    if (download == NULL) {
      return 0;
    }
    int64_t total = [[(WKDownload *)download progress] totalUnitCount];
    return total > 0 ? (double)total : 0;
  }
}
