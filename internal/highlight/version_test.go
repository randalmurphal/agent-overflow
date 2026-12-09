package highlight

import (
	"testing"

	"agent-overflow/internal/highlight/grammars"
)

func TestSchemaVersionStableAndNonEmpty(t *testing.T) {
	v := SchemaVersion()
	if v == "" {
		t.Fatal("SchemaVersion() must not be empty")
	}
	if v != SchemaVersion() {
		t.Fatal("SchemaVersion() must be stable within a process")
	}
}

func TestSchemaDigestDeterministic(t *testing.T) {
	first, second := grammars.SchemaDigest(), grammars.SchemaDigest()
	if first != second {
		t.Fatal("SchemaDigest() must be deterministic")
	}
	if first == 0 {
		t.Fatal("SchemaDigest() over embedded queries must not be zero")
	}
}
