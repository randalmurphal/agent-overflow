//go:build darwin && cgo && !ios && !server && !nogui

#import <AppKit/AppKit.h>
#import <WebKit/WebKit.h>

#include "undoprobe_darwin.h"

extern void aoUndoProbeEditsDone(uintptr_t handle, char *failure, char *timing);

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

// stallLimit is how long one stage of one edit may go without progress
// before the run fails naming the stage.
static const NSTimeInterval stallLimit = 15;

// AOEditRun types edits one at a time: run the edit script, then post an
// application event and wait until the undo group the edit opened has
// closed. AppKit closes an open group at the end of each event it
// dispatches, as it does after every real keystroke, so every edit is
// exactly one group. The close notification starts the next edit rather
// than a polling timer: a hidden background app's timers can be coalesced
// to seconds.
@interface AOEditRun : NSObject
@end

@implementation AOEditRun {
  WKWebView *_web;
  NSUndoManager *_undo;
  int _total;
  int _typed;
  uintptr_t _handle;
  NSUInteger _closed;
  NSUInteger _closedTarget;
  NSString *_stage;
  NSDate *_stageSince;
  id _observer;
  dispatch_source_t _watchdog;
  BOOL _finished;
  NSDate *_started;
  NSTimeInterval _inScript;
  NSTimeInterval _inGroupClose;
  NSDate *_closeSince;
  id<NSObject> _activity;
}

// aoCurrentRun is the run in progress, for aoUndoProbeProgress.
static __weak AOEditRun *aoCurrentRun;

- (instancetype)initWithWebView:(WKWebView *)web undo:(NSUndoManager *)undo total:(int)total handle:(uintptr_t)handle {
  self = [super init];
  _web = web;
  _undo = undo;
  _total = total;
  _handle = handle;
  return self;
}

- (void)start {
  __weak AOEditRun *weakSelf = self;
  _observer = [[NSNotificationCenter defaultCenter] addObserverForName:NSUndoManagerDidCloseUndoGroupNotification
                                                                object:_undo
                                                                 queue:nil
                                                            usingBlock:^(NSNotification *note) {
                                                              AOEditRun *run = weakSelf;
                                                              if (run != nil) {
                                                                run->_closed++;
                                                                [run checkGroupClosed];
                                                              }
                                                            }];
  _watchdog = dispatch_source_create(DISPATCH_SOURCE_TYPE_TIMER, 0, 0, dispatch_get_main_queue());
  dispatch_source_set_timer(_watchdog, dispatch_time(DISPATCH_TIME_NOW, NSEC_PER_SEC), NSEC_PER_SEC, NSEC_PER_SEC / 10);
  // The run holds itself through this handler until finish cancels it.
  dispatch_source_set_event_handler(_watchdog, ^{
    [self checkStall];
  });
  dispatch_resume(_watchdog);
  // Keep App Nap from throttling the run in this hidden, background app.
  _activity = [[NSProcessInfo processInfo] beginActivityWithOptions:NSActivityUserInitiated | NSActivityLatencyCritical
                                                             reason:@"uiwindow undo probe typing edits"];
  _started = [NSDate date];
  aoCurrentRun = self;
  [self typeNext];
}

// enterStage starts the stall clock for stage; re-entering the current
// stage, as the textarea wait does on every retry, keeps it running.
- (void)enterStage:(NSString *)stage {
  if ([_stage isEqualToString:stage]) {
    return;
  }
  _stage = stage;
  _stageSince = [NSDate date];
}

- (void)checkStall {
  if (_finished || -[_stageSince timeIntervalSinceNow] < stallLimit) {
    return;
  }
  [self finish:[NSString stringWithFormat:@"edit %d of %d made no progress for %.0fs while %@ (undo groups closed: %lu, grouping level: %ld)",
                                          _typed + 1, _total, stallLimit, _stage, (unsigned long)_closed,
                                          (long)[_undo groupingLevel]]];
}

- (void)typeNext {
  if (_finished) {
    return;
  }
  if (_typed == _total) {
    [self finish:nil];
    return;
  }
  [self enterStage:@"running the edit script"];
  [self runScript];
}

- (void)runScript {
  // Inserting at the start of the field each time keeps WebKit from
  // coalescing the edits into one typing step. null means the page has not
  // parsed its textarea yet.
  // Count from before the script runs: AppKit may close the edit's group
  // before its reply arrives.
  _closedTarget = _closed + 1;
  NSDate *sent = [NSDate date];
  NSString *script = @"(() => { const t = document.querySelector('textarea'); if (!t) return null; t.focus(); "
                     @"t.setSelectionRange(0, 0); return document.execCommand('insertText', false, 'w '); })()";
  [_web evaluateJavaScript:script
         completionHandler:^(id result, NSError *error) {
           if (self->_finished) {
             return;
           }
           self->_inScript -= [sent timeIntervalSinceNow];
           if (error == nil && (result == nil || result == [NSNull null])) {
             [self enterStage:@"waiting for the page's textarea"];
             dispatch_after(dispatch_time(DISPATCH_TIME_NOW, 50 * NSEC_PER_MSEC), dispatch_get_main_queue(), ^{
               [self runScript];
             });
             return;
           }
           if (error != nil || ![result respondsToSelector:@selector(boolValue)] || ![result boolValue]) {
             [self finish:error != nil ? [error description] : @"execCommand insertText was refused"];
             return;
           }
           [self enterStage:@"waiting for the edit's undo group to close"];
           self->_closeSince = [NSDate date];
           [self closeGroup];
         }];
}

// checkGroupClosed starts the next edit once the edit's group has closed.
- (void)checkGroupClosed {
  if (_finished || _closeSince == nil || _closed < _closedTarget) {
    return;
  }
  _inGroupClose -= [_closeSince timeIntervalSinceNow];
  _closeSince = nil;
  _typed++;
  // Leave AppKit's undo notification before running the next script.
  dispatch_async(dispatch_get_main_queue(), ^{
    [self typeNext];
  });
}

// closeGroup posts an event to close the edit's open group. The edit's
// registration reaches this process just before the script's reply, so
// the group is normally open (or already closed) here; the slow retry
// covers a registration that arrives later.
- (void)closeGroup {
  if (_finished || _closeSince == nil) {
    return;
  }
  [self checkGroupClosed];
  if (_closeSince == nil) {
    return;
  }
  if ([_undo groupingLevel] > 0) {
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
  }
  NSDate *since = _closeSince;
  dispatch_after(dispatch_time(DISPATCH_TIME_NOW, 200 * NSEC_PER_MSEC), dispatch_get_main_queue(), ^{
    if (self->_closeSince == since) {
      [self closeGroup];
    }
  });
}

- (NSString *)timing {
  return [NSString stringWithFormat:@"%d of %d edits in %.3fs: %.3fs awaiting script replies, %.3fs awaiting group closes",
                                    _typed, _total, -[_started timeIntervalSinceNow], _inScript, _inGroupClose];
}

- (void)finish:(NSString *)failure {
  if (_finished) {
    return;
  }
  _finished = YES;
  dispatch_source_cancel(_watchdog);
  [[NSNotificationCenter defaultCenter] removeObserver:_observer];
  [[NSProcessInfo processInfo] endActivity:_activity];
  aoUndoProbeEditsDone(_handle, failure == nil ? NULL : strdup([failure UTF8String]), strdup([[self timing] UTF8String]));
}

@end

void aoUndoProbeTypeEdits(void *window, int count, uintptr_t handle) {
  NSWindow *w = (__bridge NSWindow *)window;
  WKWebView *web = aoFindWebView([w contentView]);
  if (web == nil || [w undoManager] == nil) {
    aoUndoProbeEditsDone(handle, strdup("window hosts no WKWebView or has no undo manager"), NULL);
    return;
  }
  [[[AOEditRun alloc] initWithWebView:web undo:[w undoManager] total:count handle:handle] start];
}

char *aoUndoProbeProgress(void) {
  AOEditRun *run = aoCurrentRun;
  return run == nil ? NULL : strdup([[run timing] UTF8String]);
}
