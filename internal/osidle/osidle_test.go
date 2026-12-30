package osidle

import "testing"

func TestActiveNowIsFalseInsideGoTest(t *testing.T) {
	if ActiveNow() {
		t.Fatal("ActiveNow() returned true inside a test binary; tests must inject a deterministic probe")
	}
}
