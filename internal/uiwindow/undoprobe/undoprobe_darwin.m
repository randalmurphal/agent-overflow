//go:build darwin && cgo && !ios && !server && !nogui

#import <AppKit/AppKit.h>
#import <WebKit/WebKit.h>

#include "undoprobe_darwin.h"

extern void aoUndoProbeEditsDone(uintptr_t handle, char *failure);

static WKWebView *aoFindWebView(NSView *view) {
  if ([view isKindOfClass:[WKWebView class]]) {
    return (WKWebView *)view;
  }
  for (NSView *child in [view subviews]) {
    WKWebView *found = aoFindWebView(child);
    if (found != nil) {
      return found;
    }
  }
  return nil;
}

unsigned long aoUndoProbeLevels(void *window) {
  return [[(__bridge NSWindow *)window undoManager] levelsOfUndo];
}

void aoUndoProbeSetLevels(void *window, unsigned long levels) {
  [[(__bridge NSWindow *)window undoManager] setLevelsOfUndo:levels];
}

bool aoUndoProbeShellSharesUndo(void *window) {
  NSWindow *w = (__bridge NSWindow *)window;
  WKWebView *web = aoFindWebView([w contentView]);
  return web != nil && [w undoManager] != nil && [web undoManager] == [w undoManager];
}

// The browser pane hosts its WKWebViews as nested subviews of the window's
// content view; this adds one the same way and asks which manager it uses.
bool aoUndoProbeHostedSharesUndo(void *window) {
  NSWindow *w = (__bridge NSWindow *)window;
  NSView *clip = [[NSView alloc] initWithFrame:NSMakeRect(0, 0, 10, 10)];
  WKWebView *web = [[WKWebView alloc] initWithFrame:NSMakeRect(0, 0, 10, 10)
                                      configuration:[WKWebViewConfiguration new]];
  [clip addSubview:web];
  [[w contentView] addSubview:clip];
  bool shared = [w undoManager] != nil && [web undoManager] == [w undoManager];
  [clip removeFromSuperview];
  return shared;
}

int aoUndoProbeDrain(void *window) {
  NSUndoManager *undo = [(__bridge NSWindow *)window undoManager];
  int steps = 0;
  while ([undo canUndo] && steps < 1000000) {
    [undo undo];
    steps++;
  }
  return steps;
}

static void aoUndoProbeStep(WKWebView *web, int remaining, uintptr_t handle) {
  if (remaining == 0) {
    aoUndoProbeEditsDone(handle, NULL);
    return;
  }
  // Inserting at the start of the field each time keeps WebKit from
  // coalescing the edits into one typing step. null means the page has not
  // parsed its textarea yet.
  NSString *script = @"(() => { const t = document.querySelector('textarea'); if (!t) return null; t.focus(); "
                     @"t.setSelectionRange(0, 0); return document.execCommand('insertText', false, 'w '); })()";
  [web evaluateJavaScript:script
        completionHandler:^(id result, NSError *error) {
          if (error == nil && (result == nil || result == [NSNull null])) {
            dispatch_after(dispatch_time(DISPATCH_TIME_NOW, 50 * NSEC_PER_MSEC), dispatch_get_main_queue(), ^{
              aoUndoProbeStep(web, remaining, handle);
            });
            return;
          }
          if (error != nil || ![result respondsToSelector:@selector(boolValue)] || ![result boolValue]) {
            NSString *reason = error != nil ? [error description] : @"execCommand insertText was refused";
            aoUndoProbeEditsDone(handle, strdup([reason UTF8String]));
            return;
          }
          // AppKit closes an undo group at the end of each event it
          // dispatches, as it does after every real keystroke.
          [NSApp postEvent:[NSEvent otherEventWithType:NSEventTypeApplicationDefined
                                              location:NSZeroPoint
                                         modifierFlags:0
                                             timestamp:0
                                          windowNumber:0
                                               context:nil
                                               subtype:0
                                                 data1:0
                                                 data2:0]
                   atStart:NO];
          dispatch_after(dispatch_time(DISPATCH_TIME_NOW, 10 * NSEC_PER_MSEC), dispatch_get_main_queue(), ^{
            aoUndoProbeStep(web, remaining - 1, handle);
          });
        }];
}

void aoUndoProbeTypeEdits(void *window, int count, uintptr_t handle) {
  WKWebView *web = aoFindWebView([(__bridge NSWindow *)window contentView]);
  if (web == nil) {
    aoUndoProbeEditsDone(handle, strdup("window hosts no WKWebView"));
    return;
  }
  aoUndoProbeStep(web, count, handle);
}
