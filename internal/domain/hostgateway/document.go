package hostgateway

import (
	"bytes"
	"fmt"
	"time"

	"github.com/hasankaradmir/karga-sdk/resource"
	"go.yaml.in/yaml/v3"
)

// Document header.
const (
	DocumentAPIVersion = resource.APIVersion
	DocumentKind       = "Gateway"
)

type document struct {
	APIVersion string   `yaml:"apiVersion"`
	Kind       string   `yaml:"kind"`
	Spec       Settings `yaml:"spec"`
}

// ParseDocument reads a gateway document as the user wrote it: an unknown field, apiVersion or
// kind is an error (a typo is not ignored); what is not set takes its default. It does not
// validate the values (Validate).
func ParseDocument(data []byte) (Settings, error) {
	var d document
	if len(bytes.TrimSpace(data)) > 0 {
		dec := yaml.NewDecoder(bytes.NewReader(data))
		dec.KnownFields(true)
		if err := dec.Decode(&d); err != nil {
			return Settings{}, err
		}
	}
	switch {
	case d.APIVersion != DocumentAPIVersion:
		return Settings{}, fmt.Errorf("apiVersion %q: want %s", d.APIVersion, DocumentAPIVersion)
	case d.Kind != DocumentKind:
		return Settings{}, fmt.Errorf("kind %q: want %s", d.Kind, DocumentKind)
	}
	return WithDefaults(d.Spec), nil
}

func WithDefaults(s Settings) Settings {
	if len(s.Listen) == 0 {
		s.Listen = []string{DefaultListen}
	}
	if s.Listeners == nil { // never set (an empty list is the administrator's choice)
		s.Listeners = DefaultListeners()
	}
	return s
}

// Document writes settings as a gateway document.
func Document(s Settings) []byte {
	if s.Listeners == nil {
		s.Listeners = []Listener{}
	}
	data, _ := yaml.Marshal(document{APIVersion: DocumentAPIVersion, Kind: DocumentKind, Spec: s}) // plain structs
	return data
}

// SettingsRevision is one applied revision of the settings: when, by whom, from what ("apply",
// "edit", "rollback 3").
type SettingsRevision struct {
	Revision int       `yaml:"revision"`
	Time     time.Time `yaml:"time"`
	Actor    string    `yaml:"actor,omitempty"`
	Source   string    `yaml:"source"`
}

// KeepRevisions is how many settings revisions are kept.
const KeepRevisions = 10
