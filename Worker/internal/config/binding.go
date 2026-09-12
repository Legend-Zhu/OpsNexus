package config

import (
	"encoding/json"
	"fmt"
	"strings"

	"gopkg.in/yaml.v3"
)

// SecretBinding accepts two YAML/JSON shapes: the legacy plain string
// ("secrets: [registry-auth]") and the refined mapping
// ("secrets: [{name: tls-cert, target: ..., uid: ..., gid: ..., mode: 0o400}]").
// Marshaling emits the plain string when only the name is set so adopted and
// reverse-translated configs stay minimal and byte-stable for diffing.

// UnmarshalYAML implements yaml.Unmarshaler.
func (b *SecretBinding) UnmarshalYAML(node *yaml.Node) error {
	switch node.Kind {
	case yaml.ScalarNode:
		if node.Tag == "!!null" {
			return fmt.Errorf("secret/config binding must not be empty")
		}
		*b = SecretBinding{Name: strings.TrimSpace(node.Value)}
		return nil
	case yaml.MappingNode:
		var raw struct {
			Name   string `yaml:"name"`
			Target string `yaml:"target"`
			UID    string `yaml:"uid"`
			GID    string `yaml:"gid"`
			Mode   uint32 `yaml:"mode"`
		}
		if err := node.Decode(&raw); err != nil {
			return err
		}
		if strings.TrimSpace(raw.Name) == "" {
			return fmt.Errorf("secret/config binding requires name")
		}
		*b = SecretBinding{Name: strings.TrimSpace(raw.Name), Target: raw.Target, UID: raw.UID, GID: raw.GID, Mode: raw.Mode}
		return nil
	default:
		return fmt.Errorf("secret/config binding must be a name string or a {name, target, uid, gid, mode} mapping")
	}
}

// MarshalYAML implements yaml.Marshaler.
func (b SecretBinding) MarshalYAML() (any, error) {
	if b.plain() {
		return b.Name, nil
	}
	return map[string]any{
		"name":   b.Name,
		"target": b.Target,
		"uid":    b.UID,
		"gid":    b.GID,
		"mode":   b.Mode,
	}, nil
}

// UnmarshalJSON implements json.Unmarshaler.
func (b *SecretBinding) UnmarshalJSON(data []byte) error {
	var s string
	if err := json.Unmarshal(data, &s); err == nil {
		if strings.TrimSpace(s) == "" {
			return fmt.Errorf("secret/config binding must not be empty")
		}
		*b = SecretBinding{Name: strings.TrimSpace(s)}
		return nil
	}
	var raw struct {
		Name   string `json:"name"`
		Target string `json:"target"`
		UID    string `json:"uid"`
		GID    string `json:"gid"`
		Mode   uint32 `json:"mode"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return fmt.Errorf("secret/config binding must be a name string or a {name,target,uid,gid,mode} object")
	}
	if strings.TrimSpace(raw.Name) == "" {
		return fmt.Errorf("secret/config binding requires name")
	}
	*b = SecretBinding{Name: strings.TrimSpace(raw.Name), Target: raw.Target, UID: raw.UID, GID: raw.GID, Mode: raw.Mode}
	return nil
}

// MarshalJSON implements json.Marshaler.
func (b SecretBinding) MarshalJSON() ([]byte, error) {
	if b.plain() {
		return json.Marshal(b.Name)
	}
	return json.Marshal(map[string]any{
		"name":   b.Name,
		"target": b.Target,
		"uid":    b.UID,
		"gid":    b.GID,
		"mode":   b.Mode,
	})
}

// NetworkAttachment accepts two YAML/JSON shapes: the legacy plain string
// ("networks: [opsguard_default]") and the refined mapping
// ("networks: [{network: opsguard_default, aliases: [worker]}]").
// Marshaling emits the plain string when no aliases are set so adopted and
// reverse-translated configs stay minimal and byte-stable for diffing.

// UnmarshalYAML implements yaml.Unmarshaler.
func (n *NetworkAttachment) UnmarshalYAML(node *yaml.Node) error {
	switch node.Kind {
	case yaml.ScalarNode:
		if node.Tag == "!!null" {
			return fmt.Errorf("network attachment must not be empty")
		}
		*n = NetworkAttachment{Network: strings.TrimSpace(node.Value)}
		return nil
	case yaml.MappingNode:
		var raw struct {
			Network string   `yaml:"network"`
			Aliases []string `yaml:"aliases"`
		}
		if err := node.Decode(&raw); err != nil {
			return err
		}
		if strings.TrimSpace(raw.Network) == "" {
			return fmt.Errorf("network attachment requires network")
		}
		*n = NetworkAttachment{Network: strings.TrimSpace(raw.Network), Aliases: raw.Aliases}
		return nil
	default:
		return fmt.Errorf("network attachment must be a name string or a {network, aliases} mapping")
	}
}

// MarshalYAML implements yaml.Marshaler.
func (n NetworkAttachment) MarshalYAML() (any, error) {
	if n.plain() {
		return n.Network, nil
	}
	return map[string]any{
		"network": n.Network,
		"aliases": n.Aliases,
	}, nil
}

// UnmarshalJSON implements json.Unmarshaler.
func (n *NetworkAttachment) UnmarshalJSON(data []byte) error {
	var s string
	if err := json.Unmarshal(data, &s); err == nil {
		if strings.TrimSpace(s) == "" {
			return fmt.Errorf("network attachment must not be empty")
		}
		*n = NetworkAttachment{Network: strings.TrimSpace(s)}
		return nil
	}
	var raw struct {
		Network string   `json:"network"`
		Aliases []string `json:"aliases"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return fmt.Errorf("network attachment must be a name string or a {network,aliases} object")
	}
	if strings.TrimSpace(raw.Network) == "" {
		return fmt.Errorf("network attachment requires network")
	}
	*n = NetworkAttachment{Network: strings.TrimSpace(raw.Network), Aliases: raw.Aliases}
	return nil
}

// MarshalJSON implements json.Marshaler.
func (n NetworkAttachment) MarshalJSON() ([]byte, error) {
	if n.plain() {
		return json.Marshal(n.Network)
	}
	return json.Marshal(map[string]any{
		"network": n.Network,
		"aliases": n.Aliases,
	})
}
