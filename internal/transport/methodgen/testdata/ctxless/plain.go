// Package ctxless is the methodgen fixture for the leading-context rule:
// methods that take one, methods that do not, and a file that imports
// package context under another name. Under testdata/, so the go tool
// never builds it.
package ctxless

import "context"

// Eta is the fixture receiver.
type Eta struct{}

// Leading takes its context first.
//
//ao:scope host
//ao:route home
func (e *Eta) Leading(ctx context.Context, name string) {}

// Trailing takes a context, but not first.
//
//ao:scope host
//ao:route home
func (e *Eta) Trailing(name string, ctx context.Context) {}

// Bare takes no context.
//
//ao:scope host
//ao:route home
func (e *Eta) Bare() {}
