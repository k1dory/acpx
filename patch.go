package acpx

import (
	"bytes"
	"encoding/json"
	"fmt"
)

// patch is one optional field of an update that changes a stored value: absent leaves the value,
// null clears it (where the protocol says so), a value replaces it.
type patch[T any] struct {
	set, null bool
	value     T
}

func (p *patch[T]) UnmarshalJSON(b []byte) error {
	*p = patch[T]{set: true}
	if bytes.Equal(bytes.TrimSpace(b), []byte("null")) {
		p.null = true
		return nil
	}
	return json.Unmarshal(b, &p.value)
}

// apply puts the patch on a stored value. nullClears: an explicit null clears it.
func (p patch[T]) apply(dst *T, nullClears bool) {
	switch {
	case !p.set:
	case !p.null:
		*dst = p.value
	case nullClears:
		var zero T
		*dst = zero
	}
}

// wireJSON is the JSON an update travels as: v is an SDK type of either protocol version (they
// marshal to what was on the wire) or raw JSON. The trackers read that JSON, so that one
// implementation serves both protocols and neither SDK's types.
func wireJSON(v any) ([]byte, error) {
	switch v := v.(type) {
	case json.RawMessage:
		return v, nil
	case []byte:
		return v, nil
	}
	b, err := json.Marshal(v)
	if err != nil {
		return nil, fmt.Errorf("acpx: update: %w", err)
	}
	return b, nil
}

func updateKind(b []byte) string {
	var k struct {
		SessionUpdate string `json:"sessionUpdate"`
	}
	_ = json.Unmarshal(b, &k)
	return k.SessionUpdate
}
