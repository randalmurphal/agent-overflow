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
// the session starts as (Kind), and the provider and model it runs on.
// Every way in decodes it with UnmarshalJSON or ParseChoice, which validate
// it, and the store holds Encode's form. Two choices are the same when
// their values are (Same), whatever bytes carried them.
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

// UnmarshalJSON decodes a JSON object with only Choice's fields, each a
// string, and validates it. encoding/json refuses data after the value
// before it calls this, and null or another kind of value fails the decode
// or the validation.
func (c *Choice) UnmarshalJSON(raw []byte) error {
	type fields Choice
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

// ParseChoice decodes a choice as the store holds it (Encode), nil for
// none.
func ParseChoice(stored string) (*Choice, error) {
	if stored == "" {
		return nil, nil
	}
	var c Choice
	if err := json.Unmarshal([]byte(stored), &c); err != nil {
		if errors.Is(err, ErrInvalidChoice) {
			return nil, err
		}
		return nil, fmt.Errorf("%w: %w", ErrInvalidChoice, err)
	}
	return &c, nil
}

// Encode is c's one stored form, empty for none: the fields in their
// declared order, so equal choices encode to the same bytes.
func Encode(c *Choice) (string, error) {
	if c == nil {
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

// Same reports whether a and b stage the same next session, or both none.
func Same(a, b *Choice) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}
