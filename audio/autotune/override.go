package autotune

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
)

// Override est le réglage d'une requête : chaque champ absent garde la valeur
// du service. En JSON, true et false allument ou éteignent l'effet avec les
// réglages du service ; un objet change les champs qu'il nomme et allume
// l'effet, sauf "enabled": false.
type Override struct {
	Enabled *bool    `json:"enabled,omitempty"`
	Flatten *float64 `json:"flatten,omitempty"`
	Scale   *string  `json:"scale,omitempty"`
	Root    *string  `json:"root,omitempty"`
	Metal   *float64 `json:"metal,omitempty"`
	Glide   *float64 `json:"glide,omitempty"`
	Hold    *float64 `json:"hold,omitempty"`
}

func (o *Override) UnmarshalJSON(data []byte) error {
	data = bytes.TrimSpace(data)
	switch string(data) {
	case "true", "false":
		on := string(data) == "true"
		*o = Override{Enabled: &on}
		return nil
	case "null":
		*o = Override{}
		return nil
	}
	type plain Override
	var p plain
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&p); err != nil {
		return &Error{fmt.Sprintf("autotune: %v", err)}
	}
	*o = Override(p)
	if o.Enabled == nil {
		on := true
		o.Enabled = &on
	}
	return nil
}

// Error est un réglage d'autotune illisible : à rendre tel quel au client,
// plutôt qu'un « JSON invalide » qui ne dirait pas quoi corriger.
type Error struct{ msg string }

func (e *Error) Error() string { return e.msg }

// ParseSwitch lit la forme courte d'une URL (?autotune=on).
func ParseSwitch(s string) (Override, error) {
	var on bool
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "1", "on", "true", "yes", "oui":
		on = true
	case "0", "off", "false", "no", "non":
	default:
		return Override{}, fmt.Errorf("autotune %q : on ou off", s)
	}
	return Override{Enabled: &on}, nil
}

// Apply pose la requête sur les réglages du service.
func (o Override) Apply(base Params) Params {
	if o.Enabled != nil {
		base.Enabled = *o.Enabled
	}
	if o.Flatten != nil {
		base.Flatten = *o.Flatten
	}
	if o.Scale != nil {
		base.Scale = *o.Scale
	}
	if o.Root != nil {
		base.Root = *o.Root
	}
	if o.Metal != nil {
		base.Metal = *o.Metal
	}
	if o.Glide != nil {
		base.Glide = *o.Glide
	}
	if o.Hold != nil {
		base.Hold = *o.Hold
	}
	return base
}
