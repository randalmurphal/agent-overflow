package sessionswitch

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"agent-overflow/internal/provider"
)

// KindDifferent starts the next session on different work: its opening
// block tells it of the thread's work, and it reads the earlier turns only
// when it needs them (Block).
const KindDifferent = "different"

// ErrInvalidChoice is a staged choice that does not validate.
var ErrInvalidChoice = errors.New("invalid next session")

// Choice is the next session a thread's draft stages for its send: what
// the session starts as (Kind), and the provider and model it runs on. The
// zero Choice stages nothing (IsZero); it is absent from JSON (omitzero)
// and NULL in the store. Every way in decodes it with UnmarshalJSON or
// ParseChoice, which validate any other value, and the store holds
// Encode's form. A Choice is a comparable value, so == compares what two
// choices stage, whatever bytes carried them.
type Choice struct {
	Kind     string `json:"kind"`
	Provider string `json:"provider"`
	Model    string `json:"model"`
}

// Validate refuses a kind other than KindDifferent, a provider Agent
// Overflow does not run, and a model that is empty, padded with spaces or
// longer than MaxTextBytes. Whether the provider offers the model is the
// switch's to check.
func (c Choice) Validate() error {
	switch {
	case c.Kind != KindDifferent:
		return fmt.Errorf("%w: unknown kind %q", ErrInvalidChoice, c.Kind)
	case !provider.IsKnownProvider(c.Provider):
		return fmt.Errorf("%w: unknown provider %q", ErrInvalidChoice, c.Provider)
	case c.Model == "" || strings.TrimSpace(c.Model) != c.Model || len(c.Model) > MaxTextBytes:
		return fmt.Errorf("%w: model %q", ErrInvalidChoice, c.Model)
	}
	return nil
}

// IsZero reports whether c stages nothing.
func (c Choice) IsZero() bool {
	return c == Choice{}
}

// UnmarshalJSON decodes null as nothing staged, and otherwise a JSON object
// with only Choice's fields, each a string, which it validates.
// encoding/json refuses data after the value before it calls this, and
// another kind of value fails the decode.
func (c *Choice) UnmarshalJSON(raw []byte) error {
	type fields Choice
	if string(bytes.TrimSpace(raw)) == "null" {
		*c = Choice{}
		return nil
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	var decoded fields
	if err := decoder.Decode(&decoded); err != nil {
		return fmt.Errorf("%w: %w", ErrInvalidChoice, err)
	}
	if err := Choice(decoded).Validate(); err != nil {
		return err
	}
	*c = Choice(decoded)
	return nil
}

// ParseChoice decodes a choice as the store holds it (Encode), the zero
// Choice for none.
func ParseChoice(stored string) (Choice, error) {
	if stored == "" {
		return Choice{}, nil
	}
	var c Choice
	if err := json.Unmarshal([]byte(stored), &c); err != nil {
		if errors.Is(err, ErrInvalidChoice) {
			return Choice{}, err
		}
		return Choice{}, fmt.Errorf("%w: %w", ErrInvalidChoice, err)
	}
	if c.IsZero() {
		return Choice{}, fmt.Errorf("%w: a stored null", ErrInvalidChoice)
	}
	return c, nil
}

// Encode is c's one stored form, empty for none: the fields in their
// declared order, so equal choices encode to the same bytes.
func Encode(c Choice) (string, error) {
	if c.IsZero() {
		return "", nil
	}
	if err := c.Validate(); err != nil {
		return "", err
	}
	raw, err := json.Marshal(c)
	if err != nil {
		return "", fmt.Errorf("encode the next session: %w", err)
	}
	return string(raw), nil
}
