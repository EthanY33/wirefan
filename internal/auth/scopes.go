package auth

import (
	"bytes"
	"encoding/json"
	"errors"
	"slices"
	"strings"
)

// Scopes limits what an API key may do. A key made without scopes has a nil
// *Scopes, which limits nothing.
type Scopes struct {
	// Publish is false for a key that may only listen. Nil means it may publish.
	Publish *bool `json:"publish,omitempty"`
	// ChannelPrefixes are what the name of a channel has to start with, in the
	// same case, for the key to use it. Nil means any channel and an empty list
	// means none, which omitempty would write as if it were nil.
	ChannelPrefixes []string `json:"channel_prefixes,omitzero"`
}

// MayPublish reports whether the key may publish at all.
func (s *Scopes) MayPublish() bool {
	return s == nil || s.Publish == nil || *s.Publish
}

// AllowsChannel reports whether the key may use the channel called name.
func (s *Scopes) AllowsChannel(name string) bool {
	if s == nil || s.ChannelPrefixes == nil {
		return true
	}
	return slices.ContainsFunc(s.ChannelPrefixes, func(p string) bool {
		return strings.HasPrefix(name, p)
	})
}

// ParseScopes reads the scopes an operator sent for a new key, and the ones the
// key store kept. It is strict, because a limit that it skipped would leave the
// key with more access than somebody meant to give it. Whether the prefixes can
// start a channel name is for the caller to check.
func ParseScopes(raw []byte) (*Scopes, error) {
	malformed := errors.New("scopes must be an object with publish (true or false), channel_prefixes (a list of strings) or both")
	// Into Scopes a null would read as a field that is missing, so as no limit.
	var fields map[string]any
	if err := json.Unmarshal(raw, &fields); err != nil {
		return nil, malformed
	}
	for _, v := range fields {
		if v == nil {
			return nil, malformed
		}
	}
	var s Scopes
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&s); err != nil {
		return nil, malformed
	}
	switch {
	case s.MayPublish() && s.ChannelPrefixes == nil:
		return nil, errors.New("scopes limits nothing: set publish to false, list channel_prefixes, or leave scopes out for a key with full access")
	case s.ChannelPrefixes != nil && len(s.ChannelPrefixes) == 0:
		return nil, errors.New("channel_prefixes is empty: list at least one prefix, or leave it out to allow every channel")
	case slices.Contains(s.ChannelPrefixes, ""):
		return nil, errors.New("channel_prefixes holds an empty prefix, which every channel name starts with")
	}
	return &s, nil
}
