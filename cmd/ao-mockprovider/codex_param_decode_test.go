package main

import (
	"encoding/json"
	"testing"
)

func TestScalarParamDecodeFallback(t *testing.T) {
	params := json.RawMessage(`{"enabled":true,"count":7,"wrong":"no"}`)
	if !readParamBool(params, "enabled") || readParamBool(params, "wrong") || readParamBool(params, "missing") {
		t.Fatal("boolean parameter decode or fallback failed")
	}
	if readParamInt(params, "count") != 7 || readParamInt(params, "wrong") != 0 || readParamInt(params, "missing") != 0 {
		t.Fatal("integer parameter decode or fallback failed")
	}
}
