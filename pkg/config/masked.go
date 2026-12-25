package config

import (
	"bytes"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"

	"gopkg.in/yaml.v3"
)

// maskedSecret is what MaskedYAML writes in place of a secret.
const maskedSecret = "***"

// secretWords mark a setting as a secret when its name contains one of them,
// in any case: webhookHmacSecret, identityServiceApiKey, producerAuthConfig.
// A setting added under such a name is masked without a line here.
var secretWords = []string{"token", "secret", "password", "key", "authconfig"}

// pathSuffix ends the name of a setting that holds the path of a file, such as
// keyFile. The path is no secret, whatever is in the file, and it is what an
// operator checks.
const pathSuffix = "file"

// userInfo matches the user and the password in a URL.
var userInfo = regexp.MustCompile(`://[^/]*@`)

// MaskedYAML renders the configuration as a configuration file with every
// setting in it, for a person to read what the server runs with. The value
// of a setting named like a secret, and the user and password in a URL, are
// replaced; an empty secret stays empty, which shows that it is not set.
//
// It fails when persistenceConfig or the configuration of an auth provider
// does not decode; Validate and the loader report why.
func (c *Config) MaskedYAML() ([]byte, error) {
	pebble, err := c.Pebble()
	if err != nil {
		return nil, err
	}
	persistence, err := json.Marshal(pebble)
	if err != nil {
		return nil, err
	}
	effective := *c
	effective.TLS = c.TLS.Effective()
	var tree yaml.Node
	err = tree.Encode(file{
		Config:             effective,
		PersistenceConfig:  persistence,
		ProducerAuthConfig: jsonBlock(c.ProducerAuthConfig),
		WorkerAuthConfig:   jsonBlock(c.WorkerAuthConfig),
	})
	if err != nil {
		return nil, err
	}
	mask("", &tree)

	var out bytes.Buffer
	encoder := yaml.NewEncoder(&out)
	encoder.SetIndent(2)
	if err := encoder.Encode(&tree); err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}

// MarshalYAML writes the JSON as the YAML it stands for.
func (b jsonBlock) MarshalYAML() (any, error) {
	if len(b) == 0 {
		return nil, nil
	}
	if err := checkJSON(b); err != nil {
		return nil, fmt.Errorf("a block of the configuration is %w", err)
	}
	var block any
	err := json.Unmarshal(b, &block)
	return block, err
}

// mask replaces the secrets in value, which is the value of the setting
// called name.
func mask(name string, value *yaml.Node) {
	switch {
	case isSecret(name) && holdsText(value):
		*value = yaml.Node{Kind: yaml.ScalarNode, Tag: stringTag, Value: maskedSecret}
	case value.Kind == yaml.MappingNode:
		for i := 0; i+1 < len(value.Content); i += 2 {
			mask(value.Content[i].Value, value.Content[i+1])
		}
	case value.Kind == yaml.SequenceNode:
		for _, item := range value.Content {
			mask(name, item)
		}
	case value.Kind == yaml.ScalarNode:
		value.Value = userInfo.ReplaceAllString(value.Value, "://"+maskedSecret+"@")
	}
}

func isSecret(name string) bool {
	name = strings.ToLower(name)
	if strings.HasSuffix(name, pathSuffix) {
		return false
	}
	for _, word := range secretWords {
		if strings.Contains(name, word) {
			return true
		}
	}
	return false
}

// holdsText reports whether value can hold a secret at all: a number, a
// boolean and an empty value do not.
func holdsText(value *yaml.Node) bool {
	if value.Kind == yaml.ScalarNode {
		return value.ShortTag() == stringTag && value.Value != ""
	}
	return len(value.Content) > 0
}
