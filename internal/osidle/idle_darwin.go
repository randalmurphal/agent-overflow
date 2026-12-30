//go:build darwin && cgo

package osidle

/*
#cgo LDFLAGS: -framework CoreGraphics -framework CoreFoundation
#include <CoreGraphics/CoreGraphics.h>
#include <CoreFoundation/CoreFoundation.h>

static double aoIdleSeconds(void) {
	return CGEventSourceSecondsSinceLastEventType(
		kCGEventSourceStateCombinedSessionState,
		kCGAnyInputEventType
	);
}

static int aoScreenLocked(void) {
	CFDictionaryRef dict = CGSessionCopyCurrentDictionary();
	if (dict == NULL) {
		// Fail safe: if session lock state cannot be read (e.g. non-GUI
		// session), treat as locked/inactive so phone pushes are never held.
		return 1;
	}
	int locked = 0;
	const void *val = CFDictionaryGetValue(dict, CFSTR("CGSSessionScreenIsLocked"));
	if (val != NULL && CFGetTypeID(val) == CFBooleanGetTypeID()) {
		if (CFBooleanGetValue((CFBooleanRef)val)) {
			locked = 1;
		}
	}
	CFRelease(dict);
	return locked;
}
*/
import "C"

import "time"

func platformSupported() bool { return true }

func platformIdleDuration() (time.Duration, bool) {
	secs := float64(C.aoIdleSeconds())
	if secs < 0 {
		return 0, false
	}
	return time.Duration(secs * float64(time.Second)), true
}

func platformScreenLocked() bool {
	return C.aoScreenLocked() != 0
}
