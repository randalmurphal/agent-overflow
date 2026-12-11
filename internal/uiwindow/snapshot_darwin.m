//go:build darwin && cgo && !ios && !server && !nogui

#import <AppKit/AppKit.h>
#import <WebKit/WebKit.h>
#include <math.h>
#include <stdint.h>

extern void aoWindowSnapshotDone(
	uintptr_t handle,
	const void *pngBytes,
	int pngLen,
	int width,
	int height,
	const char *errMsg
);

static WKWebView *aoFindShellWebView(NSView *view) {
	if (view == nil) {
		return nil;
	}
	if ([view isKindOfClass:[WKWebView class]]) {
		Class paneClass = NSClassFromString(@"AOWebView");
		if (paneClass == Nil || ![view isKindOfClass:paneClass]) {
			return (WKWebView *)view;
		}
	}
	for (NSView *sub in [view subviews]) {
		WKWebView *found = aoFindShellWebView(sub);
		if (found != nil) {
			return found;
		}
	}
	return nil;
}

void aoTakeWindowSnapshot(void *windowPtr, uintptr_t handle) {
	@autoreleasepool {
		NSWindow *window = (__bridge NSWindow *)windowPtr;
		if (window == nil) {
			aoWindowSnapshotDone(handle, NULL, 0, 0, 0, "native window is nil");
			return;
		}
		WKWebView *webView = aoFindShellWebView([window contentView]);
		if (webView == nil) {
			aoWindowSnapshotDone(handle, NULL, 0, 0, 0, "shell WKWebView not found in native window");
			return;
		}
		NSSize bounds = [webView bounds].size;
		int dipW = (int)llround(bounds.width);
		int dipH = (int)llround(bounds.height);
		if (dipW <= 0 || dipH <= 0) {
			aoWindowSnapshotDone(handle, NULL, 0, 0, 0, "shell WKWebView has empty bounds");
			return;
		}

		WKSnapshotConfiguration *config = [[WKSnapshotConfiguration alloc] init];
		config.rect = [webView bounds];
		[webView takeSnapshotWithConfiguration:config
		                     completionHandler:^(NSImage *image, NSError *error) {
			@autoreleasepool {
				if (error != nil) {
					const char *msg = [[error localizedDescription] UTF8String];
					aoWindowSnapshotDone(handle, NULL, 0, 0, 0, msg != NULL ? msg : "takeSnapshot failed");
					return;
				}
				if (image == nil) {
					aoWindowSnapshotDone(handle, NULL, 0, 0, 0, "takeSnapshot returned nil image");
					return;
				}
				NSRect proposed = NSMakeRect(0, 0, bounds.width, bounds.height);
				CGImageRef cgImage = [image CGImageForProposedRect:&proposed context:nil hints:nil];
				if (cgImage == NULL) {
					aoWindowSnapshotDone(handle, NULL, 0, 0, 0, "snapshot has no CGImage representation");
					return;
				}
				NSBitmapImageRep *rep = [[NSBitmapImageRep alloc] initWithCGImage:cgImage];
				NSData *png = [rep representationUsingType:NSBitmapImageFileTypePNG properties:@{}];
				if (png == nil || [png length] == 0) {
					aoWindowSnapshotDone(handle, NULL, 0, 0, 0, "failed to encode snapshot PNG");
					return;
				}
				aoWindowSnapshotDone(handle, [png bytes], (int)[png length], dipW, dipH, NULL);
			}
		}];
	}
}
