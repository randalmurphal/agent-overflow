package sessionswitch

import (
	"encoding/json"
	"errors"
	"testing"
)

// A choice decodes to the same value whatever order its keys come in, and
// encodes to one form, which decodes back to it.
func TestAChoiceIsItsValueWhateverItsKeyOrder(t *testing.T) {
	var declared, reordered Choice
	if err := json.Unmarshal([]byte(`{"kind":"different","provider":"codex","model":"gpt-5.4"}`), &declared); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(` {"model":"gpt-5.4","kind":"different","provider":"codex"} `), &reordered); err != nil {
		t.Fatal(err)
	}
	if !Same(&declared, &reordered) {
		t.Fatalf("%+v and %+v are not the same choice", declared, reordered)
	}
	encoded, err := Encode(&reordered)
	if err != nil {
		t.Fatal(err)
	}
	if want := `{"kind":"different","provider":"codex","model":"gpt-5.4"}`; encoded != want {
		t.Fatalf("the reordered choice encodes as %s, want %s", encoded, want)
	}
	back, err := ParseChoice(encoded)
	if err != nil || !Same(back, &declared) {
		t.Fatalf("the encoding parses back to %+v, %v; want %+v", back, err, declared)
	}
	if none, err := ParseChoice(""); none != nil || err != nil {
		t.Fatalf("no stored choice parses to %+v, %v; want none", none, err)
	}
	if encoded, err := Encode(nil); encoded != "" || err != nil {
		t.Fatalf("no choice encodes as %q, %v; want empty", encoded, err)
	}
	if Same(&declared, nil) || !Same(nil, nil) {
		t.Fatal("Same reads a choice and none alike, or none and none apart")
	}
}

// Every decode refuses what is not one object of the choice's fields, each
// a string, with a known kind and provider and a model, and Encode refuses
// a choice built in Go that does not validate.
func TestAChoiceThatDoesNotValidateIsRefused(t *testing.T) {
	for name, raw := range map[string]string{
		"an array":                 `[{"kind":"different","provider":"codex","model":"gpt-5.4"}]`,
		"null":                     `null`,
		"a string":                 `"different"`,
		"an unknown kind":          `{"kind":"same","provider":"codex","model":"gpt-5.4"}`,
		"no kind":                  `{"provider":"codex","model":"gpt-5.4"}`,
		"an unknown provider":      `{"kind":"different","provider":"nobody","model":"gpt-5.4"}`,
		"a provider not a string":  `{"kind":"different","provider":["codex"],"model":"gpt-5.4"}`,
		"a model not a string":     `{"kind":"different","provider":"codex","model":5}`,
		"an empty model":           `{"kind":"different","provider":"codex","model":""}`,
		"a model padded by spaces": `{"kind":"different","provider":"codex","model":" gpt-5.4"}`,
		"an unknown field":         `{"kind":"different","provider":"codex","model":"gpt-5.4","extra":1}`,
		"data after the object":    `{"kind":"different","provider":"codex","model":"gpt-5.4"}{}`,
	} {
		t.Run(name, func(t *testing.T) {
			var c Choice
			// json.Unmarshal refuses data after the object itself, before
			// UnmarshalJSON runs.
			if err := json.Unmarshal([]byte(raw), &c); err == nil {
				t.Errorf("decode accepted %+v", c)
			}
			if raw != "null" {
				if _, err := ParseChoice(raw); !errors.Is(err, ErrInvalidChoice) {
					t.Errorf("ParseChoice = %v, want ErrInvalidChoice", err)
				}
			}
		})
	}
	long := make([]byte, MaxTextBytes+1)
	for i := range long {
		long[i] = 'm'
	}
	for _, c := range []Choice{{Provider: "codex", Model: "m"}, {Kind: KindDifferent, Provider: "Codex", Model: "m"}, {Kind: KindDifferent, Provider: "codex", Model: string(long)}} {
		if _, err := Encode(&c); !errors.Is(err, ErrInvalidChoice) {
			t.Errorf("Encode(%+v) = %v, want ErrInvalidChoice", c, err)
		}
	}
}
