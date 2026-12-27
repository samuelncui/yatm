package main

import (
	"bytes"
	"fmt"
	"io"
	"reflect"

	"github.com/samuelncui/yatm/internal/config"
	"github.com/samuelncui/yatm/internal/usertext"
	yamlold "gopkg.in/yaml.v2"
	"gopkg.in/yaml.v3"
)

// convertConfiguration edits known keys while preserving unrelated YAML nodes and comments.
func convertConfiguration(original []byte, conf *config.Config, source, target string) ([]byte, error) {
	// Reject ambiguous documents before rewriting aliases or inherited configuration.
	document, err := parseConfigurationDocument(original)
	if err != nil {
		return nil, err
	}
	root := document.Content[0]
	grouped, err := groupScripts(root)
	if err != nil {
		return nil, err
	}
	paths, err := configurationMapping(root, "paths")
	if err != nil {
		return nil, err
	}
	previews, err := configurationMapping(root, "preview")
	if err != nil {
		return nil, err
	}

	// Preserve effective access before removing legacy location defaults. conf already reads the scripts
	// at their grouped place.
	expected := *conf
	changed := removeConfigurationKey(paths, "source")
	changed = removeConfigurationKey(paths, "target") || changed
	if changed {
		expected.Paths.Source, expected.Paths.Target = "", ""
		if conf.Paths.Access == nil {
			expected.Paths.Access = []config.AccessRange{}
			for index, path := range []string{source, target} {
				if path == "" || index == 1 && path == source {
					continue
				}
				expected.Paths.Access = append(expected.Paths.Access, config.AccessRange{Root: path})
			}
			var access yaml.Node
			if err := access.Encode(expected.Paths.Access); err != nil {
				return nil, err
			}
			removeConfigurationKey(paths, "access")
			paths.Content = append(paths.Content, &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: "access"}, &access)
		}
	}
	if removeConfigurationKey(previews, "generators") {
		expected.Preview.Generators = nil
		changed = true
	}
	if !changed && !grouped {
		return original, nil
	}

	// Re-parse with the service's loader semantics to verify only intended values changed.
	output, err := encodeConfiguration(document)
	if err != nil {
		return nil, err
	}
	var actual config.Config
	if err := yamlold.Unmarshal(output, &actual); err != nil {
		return nil, err
	}
	if !reflect.DeepEqual(expected, actual) {
		return nil, fmt.Errorf("configuration conversion changed unrelated effective values; review YAML manually")
	}
	return output, nil
}

// groupedConfiguration is the configuration with the flat scripts keys at their grouped place, as
// config-apply writes it.
func groupedConfiguration(original []byte) ([]byte, error) {
	document, err := parseConfigurationDocument(original)
	if err != nil {
		return nil, err
	}
	if _, err := groupScripts(document.Content[0]); err != nil {
		return nil, err
	}
	return encodeConfiguration(document)
}

func parseConfigurationDocument(original []byte) (*yaml.Node, error) {
	var document yaml.Node
	decoder := yaml.NewDecoder(bytes.NewReader(original))
	if err := decoder.Decode(&document); err != nil {
		return nil, err
	}
	var extra yaml.Node
	if err := decoder.Decode(&extra); err != io.EOF {
		return nil, fmt.Errorf("configuration must contain exactly one YAML document")
	}
	var decoded map[string]any
	if err := document.Decode(&decoded); err != nil {
		return nil, fmt.Errorf("invalid configuration mapping, %w", err)
	}
	if len(document.Content) != 1 || document.Content[0].Kind != yaml.MappingNode {
		return nil, fmt.Errorf("configuration must be a YAML mapping")
	}
	return &document, nil
}

func encodeConfiguration(document *yaml.Node) ([]byte, error) {
	var output bytes.Buffer
	encoder := yaml.NewEncoder(&output)
	encoder.SetIndent(2)
	if err := encoder.Encode(document); err != nil {
		return nil, err
	}
	if err := encoder.Close(); err != nil {
		return nil, err
	}
	return output.Bytes(), nil
}

// groupScripts moves each key of the flat scripts layout (v0.1.x and pre-stable v1) under its Media kind
// with its grouped name, keeping its value, comments and order; every configured path stays as it is.
func groupScripts(root *yaml.Node) (bool, error) {
	scripts, err := configurationMapping(root, "scripts")
	if err != nil || scripts == nil {
		return false, err
	}

	// Flat keys join a kind mapping that is already there.
	kinds := make(map[string]*yaml.Node)
	for index := 0; index < len(scripts.Content); index += 2 {
		key, value := scripts.Content[index].Value, scripts.Content[index+1]
		if key != "tape" && key != "disc" && key != "volume" {
			continue
		}
		if value.Kind != yaml.MappingNode && value.Tag != "!!null" {
			return false, fmt.Errorf("configuration scripts.%s must be an explicit mapping", key)
		}
		kinds[key] = value
	}

	// A kind mapping a flat key needs is created where its first flat key was.
	changed := false
	content := make([]*yaml.Node, 0, len(scripts.Content))
	for index := 0; index < len(scripts.Content); index += 2 {
		key, value := scripts.Content[index], scripts.Content[index+1]
		grouped, flat := config.FlatScriptKeys[key.Value]
		if !flat {
			content = append(content, key, value)
			continue
		}
		kind := kinds[grouped[0]]
		if kind == nil {
			kind = &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
			kinds[grouped[0]] = kind
			content = append(content, &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: grouped[0]}, kind)
		}
		if kind.Kind != yaml.MappingNode {
			kind.Kind, kind.Tag, kind.Value = yaml.MappingNode, "!!map", ""
		}
		for child := 0; child < len(kind.Content); child += 2 {
			if kind.Content[child].Value == grouped[1] {
				return false, usertext.With(fmt.Errorf("configuration has both scripts.%s and scripts.%s.%s; keep one", key.Value, grouped[0], grouped[1]), "The file config.yaml sets one script in the old and the new layout. Keep only one.")
			}
		}
		key.Value = grouped[1]
		kind.Content = append(kind.Content, key, value)
		changed = true
	}
	scripts.Content = content
	return changed, nil
}

func configurationMapping(parent *yaml.Node, key string) (*yaml.Node, error) {
	for index := 0; index < len(parent.Content); index += 2 {
		if parent.Content[index].Value == "<<" {
			return nil, usertext.With(fmt.Errorf("configuration conversion requires explicit mappings; expand YAML merge keys first"), "The file config.yaml uses YAML aliases or merge keys. Write the values in full, then try again.")
		}
		if parent.Content[index].Value != key {
			continue
		}
		node := parent.Content[index+1]
		if node.Kind != yaml.MappingNode && node.Tag != "!!null" {
			return nil, fmt.Errorf("configuration %s must be an explicit mapping", key)
		}
		for child := 0; child < len(node.Content); child += 2 {
			if node.Content[child].Value == "<<" || node.Content[child+1].Kind == yaml.AliasNode {
				return nil, usertext.With(fmt.Errorf("configuration %s contains aliases or merges; expand them before conversion", key), "The file config.yaml uses YAML aliases or merge keys. Write the values in full, then try again.")
			}
		}
		return node, nil
	}
	return nil, nil
}

func removeConfigurationKey(mapping *yaml.Node, key string) bool {
	if mapping == nil {
		return false
	}
	for index := 0; index < len(mapping.Content); index += 2 {
		if mapping.Content[index].Value == key {
			mapping.Content = append(mapping.Content[:index], mapping.Content[index+2:]...)
			return true
		}
	}
	return false
}
