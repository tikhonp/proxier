package mihomo

import (
	"bytes"
	"errors"
	"strconv"
	"strings"

	"go.yaml.in/yaml/v3"
)

const masked = "MASKED-BY-PROXIER"

var (
	ErrMask  = errors.New("cannot safely mask this template")
	errMoved = errors.New("keep each MASKED-BY-PROXIER value at its original YAML path")
)

// The agent only sees the template, never a config's URLs. Protect common
// credentials a member may also have pasted directly into the YAML.
func sensitive(key string, value *yaml.Node, provider bool) bool {
	switch strings.ToLower(key) {
	case "secret", "password", "passwd", "uuid", "token", "private-key", "pre-shared-key", "authentication", "header", "headers", "authorization", "client-key", "key", "users", "payload":
		return true
	case "url":
		return provider && value.Value != PlaceholderProxyURL && value.Value != PlaceholderRulesURL && value.Value != PlaceholderRulesYAMLURL
	}
	return false
}

type agentYAML struct {
	doc     yaml.Node
	hidden  map[string]*yaml.Node
	aliases bool
}

// Use parsed nodes so quoting, multiline values and flow mappings cannot
// expose part of a credential. Paths distinguish sequence indices and keys.
func parseAgentYAML(body string) (*agentYAML, error) {
	y := &agentYAML{hidden: make(map[string]*yaml.Node)}
	if err := yaml.Unmarshal([]byte(body), &y.doc); err != nil || len(y.doc.Content) != 1 {
		return nil, ErrMask
	}
	if err := y.walk(y.doc.Content[0], "", false, 0); err != nil {
		return nil, err
	}
	if y.aliases && len(y.hidden) > 0 {
		return nil, ErrMask
	}
	return y, nil
}

func (y *agentYAML) walk(n *yaml.Node, path string, provider bool, depth int) error {
	// Limit path construction for deeply nested inputs within the byte limit.
	if depth > 128 {
		return ErrMask
	}
	providers := strings.EqualFold(path, `["proxy-providers"]`) || strings.EqualFold(path, `["rule-providers"]`)
	if n.Kind == yaml.AliasNode && (providers || provider) {
		return ErrMask
	}
	if n.Anchor != "" || n.Kind == yaml.AliasNode {
		y.aliases = true
	}
	switch n.Kind {
	case yaml.MappingNode:
		for i := 0; i < len(n.Content); i += 2 {
			key, v := n.Content[i], n.Content[i+1]
			if key.Kind != yaml.ScalarNode || key.Anchor != "" || key.ShortTag() == "!!merge" {
				return ErrMask
			}
			p := path + "[" + strconv.Quote(key.Value) + "]"
			if (path == "" && strings.EqualFold(key.Value, "proxies")) || sensitive(key.Value, v, provider) {
				if _, exists := y.hidden[p]; exists {
					return ErrMask
				}
				y.hidden[p] = v
				continue
			}
			if err := y.walk(v, p, providers, depth+1); err != nil {
				return err
			}
		}
	case yaml.SequenceNode:
		for i, v := range n.Content {
			if err := y.walk(v, path+"["+strconv.Itoa(i)+"]", false, depth+1); err != nil {
				return err
			}
		}
	}
	return nil
}

func (y *agentYAML) encode() (string, error) {
	var b bytes.Buffer
	enc := yaml.NewEncoder(&b)
	enc.SetIndent(2)
	if enc.Encode(&y.doc) != nil || enc.Close() != nil || ValidateTemplate(b.Bytes()) != nil {
		return "", ErrMask
	}
	return b.String(), nil
}

type agentTemplate struct {
	original, visible string
	hidden            map[string]*yaml.Node
}

func maskTemplate(body string) (agentTemplate, error) {
	y, err := parseAgentYAML(body)
	if err != nil || strings.Contains(body, masked) {
		return agentTemplate{}, ErrMask
	}
	t := agentTemplate{original: body, visible: body, hidden: y.hidden}
	if len(y.hidden) == 0 {
		return t, nil
	}
	for path, v := range y.hidden {
		saved := *v
		t.hidden[path] = &saved
		*v = yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: masked}
	}
	t.visible, err = y.encode()
	return t, err
}

func (t agentTemplate) restore(body string) (string, error) {
	if body == t.visible {
		return t.original, nil
	}
	if err := ValidateTemplate([]byte(body)); err != nil {
		return "", err
	}
	y, err := parseAgentYAML(body)
	if err != nil {
		return "", err
	}
	if len(y.hidden) != len(t.hidden) || strings.Count(body, masked) != len(t.hidden) {
		return "", errMoved
	}
	if len(t.hidden) == 0 {
		return body, nil
	}
	for path, saved := range t.hidden {
		v := y.hidden[path]
		if v == nil || v.Kind != yaml.ScalarNode || v.Value != masked || v.Anchor != "" {
			return "", errMoved
		}
		*v = *saved
	}
	return y.encode()
}
