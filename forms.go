package acpx

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/mail"
	"net/url"
	"regexp"
	"time"
	"unicode/utf8"
)

// property is what CheckContent reads of a form field's schema. ACP forms have primitive fields
// (string, number, integer, boolean) and multi-selects (an array of strings).
type property struct {
	Type      string   `json:"type"`
	Enum      []any    `json:"enum"`
	OneOf     []choice `json:"oneOf"`
	AnyOf     []choice `json:"anyOf"`
	MinLength *int     `json:"minLength"`
	MaxLength *int     `json:"maxLength"`
	Pattern   string   `json:"pattern"`
	Format    string   `json:"format"`
	Minimum   *float64 `json:"minimum"`
	Maximum   *float64 `json:"maximum"`
	MinItems  *int     `json:"minItems"`
	MaxItems  *int     `json:"maxItems"`
	Items     *struct {
		Enum  []any    `json:"enum"`
		OneOf []choice `json:"oneOf"`
		AnyOf []choice `json:"anyOf"`
	} `json:"items"`
}

type choice struct {
	Const any `json:"const"`
}

// CheckContent holds a form's answers to its schema: the required fields, no field the schema
// does not name, each value of its field's type, among its choices when it has some, and within
// its limits (length, pattern, format, range, number of items). A pattern Go's regexp cannot
// compile is left to the agent. Content is as encoding/json decodes it, or Go integers.
func CheckContent(schema json.RawMessage, content map[string]any) error {
	var s struct {
		Properties map[string]property `json:"properties"`
		Required   []string            `json:"required"`
	}
	if err := json.Unmarshal(schema, &s); err != nil {
		return fmt.Errorf("form schema: %w", err)
	}
	for k, v := range content {
		p, ok := s.Properties[k]
		if !ok {
			return fmt.Errorf("the form has no field %q", k)
		}
		if v == nil {
			continue // absent; required fields are checked apart
		}
		if err := p.check(v); err != nil {
			return fmt.Errorf("field %q: %w", k, err)
		}
	}
	for _, k := range s.Required {
		if v, ok := content[k]; !ok || v == nil {
			return fmt.Errorf("field %q is required", k)
		}
	}
	return nil
}

func (p property) check(v any) error {
	switch p.Type {
	case "string":
		s, ok := v.(string)
		if !ok {
			return errors.New("a string is expected")
		}
		return p.checkString(s)
	case "number", "integer":
		f, ok := number(v)
		switch {
		case p.Type == "integer" && (!ok || f != math.Trunc(f)):
			return errors.New("an integer is expected")
		case !ok:
			return errors.New("a number is expected")
		case p.Minimum != nil && f < *p.Minimum:
			return fmt.Errorf("%v is less than %v", f, *p.Minimum)
		case p.Maximum != nil && f > *p.Maximum:
			return fmt.Errorf("%v is more than %v", f, *p.Maximum)
		}
	case "boolean":
		if _, ok := v.(bool); !ok {
			return errors.New("true or false is expected")
		}
	case "array":
		return p.checkList(v)
	default:
		return fmt.Errorf("the field's type %q is not one a form has", p.Type)
	}
	return nil
}

func number(v any) (float64, bool) {
	switch v := v.(type) {
	case float64:
		return v, !math.IsNaN(v) && !math.IsInf(v, 0)
	case int:
		return float64(v), true
	case int64:
		return float64(v), true
	}
	return 0, false
}

func (p property) checkString(s string) error {
	if err := among(s, p.Enum, p.OneOf, p.AnyOf); err != nil {
		return err
	}
	n := utf8.RuneCountInString(s)
	if p.MinLength != nil && n < *p.MinLength {
		return fmt.Errorf("at least %d characters are expected", *p.MinLength)
	}
	if p.MaxLength != nil && n > *p.MaxLength {
		return fmt.Errorf("at most %d characters are expected", *p.MaxLength)
	}
	if p.Pattern != "" {
		if re, err := regexp.Compile(p.Pattern); err == nil && !re.MatchString(s) {
			return fmt.Errorf("it does not match %s", p.Pattern)
		}
	}
	var err error
	switch p.Format {
	case "email":
		var a *mail.Address
		if a, err = mail.ParseAddress(s); err == nil && a.Address != s {
			err = errors.New("a name with it")
		}
	case "uri":
		var u *url.URL
		if u, err = url.Parse(s); err == nil && !u.IsAbs() {
			err = errors.New("no scheme")
		}
	case "date":
		_, err = time.Parse(time.DateOnly, s)
	case "date-time":
		_, err = time.Parse(time.RFC3339, s)
	}
	if err != nil {
		return fmt.Errorf("it is not of the format %s", p.Format)
	}
	return nil
}

func (p property) checkList(v any) error {
	items, ok := v.([]any)
	if !ok {
		return errors.New("a list is expected")
	}
	for _, it := range items {
		s, ok := it.(string)
		if !ok {
			return errors.New("a list of strings is expected")
		}
		if p.Items != nil {
			if err := among(s, p.Items.Enum, p.Items.OneOf, p.Items.AnyOf); err != nil {
				return err
			}
		}
	}
	if p.MinItems != nil && len(items) < *p.MinItems {
		return fmt.Errorf("at least %d choices are expected", *p.MinItems)
	}
	if p.MaxItems != nil && len(items) > *p.MaxItems {
		return fmt.Errorf("at most %d choices are expected", *p.MaxItems)
	}
	return nil
}

// among: s is one of the choices, when there are any.
func among(s string, enum []any, choices ...[]choice) error {
	limited := len(enum) > 0
	for _, e := range enum {
		if fmt.Sprint(e) == s {
			return nil
		}
	}
	for _, set := range choices {
		for _, c := range set {
			limited = true
			if fmt.Sprint(c.Const) == s {
				return nil
			}
		}
	}
	if !limited {
		return nil
	}
	return fmt.Errorf("%q is not one of the choices", s)
}
