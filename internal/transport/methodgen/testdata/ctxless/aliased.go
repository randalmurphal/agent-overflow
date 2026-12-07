package ctxless

import (
	stdctx "context"

	context "example.com/notcontext"
)

// Aliased takes package context under another name.
//
//ao:scope host
//ao:route home
func (e *Eta) Aliased(ctx stdctx.Context) {}

// Impostor takes a Context of a package that is named context here but is
// not package context.
//
//ao:scope host
//ao:route home
func (e *Eta) Impostor(ctx context.Context) {}
