package mihomo

import (
	"bytes"
	"errors"
	"strconv"
	"strings"

	"github.com/tikhonp/proxier/internal/platform/vault"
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
	case "secret", "age-secret-key", "password", "passwd", "uuid", "token", "private-key", "pre-shared-key", "authentication", "header", "headers", "authorization", "client-key", "key", "users", "payload":
		return true
	case "url":
		return provider && value.Value != PlaceholderProxyURL && value.Value != PlaceholderRulesURL && value.Value != PlaceholderRulesYAMLURL
	}
	return false
}

type agentYAML struct {
	doc        yaml.Node
	hidden     map[string]*yaml.Node
	aliases    bool
	headerURLs map[string]string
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
		if provider {
			if err := y.bindHeaders(n, path); err != nil {
				return err
			}
		}
		for i := 0; i < len(n.Content); i += 2 {
			key, v := n.Content[i], n.Content[i+1]
			if key.Kind != yaml.ScalarNode || key.Anchor != "" || key.ShortTag() == "!!merge" {
				return ErrMask
			}
			p := path + "[" + strconv.Quote(key.Value) + "]"
			if (path == "" && strings.EqualFold(key.Value, "proxies")) || sensitive(key.Value, v, provider) {
				if _, exists := y.hidden[p]; exists || hasYAMLReference(v) {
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

// A provider header can contain a bearer token. Restoring it under the
// same key is safe only while the request still goes to the same URL.
func (y *agentYAML) bindHeaders(n *yaml.Node, path string) error {
	var hasHeaders, hasURL bool
	var url string
	for i := 0; i < len(n.Content); i += 2 {
		switch strings.ToLower(n.Content[i].Value) {
		case "header", "headers":
			hasHeaders = true
		case "url":
			v := n.Content[i+1]
			if hasURL || v.Kind != yaml.ScalarNode {
				return ErrMask
			}
			hasURL, url = true, v.Value
		}
	}
	if hasHeaders {
		if y.headerURLs == nil {
			y.headerURLs = make(map[string]string)
		}
		y.headerURLs[path] = url
	}
	return nil
}

// Hidden subtrees are replaced wholesale. A reference inside one can
// depend on the order of two otherwise independent masked fields.
func hasYAMLReference(n *yaml.Node) bool {
	if n.Anchor != "" || n.Kind == yaml.AliasNode || n.ShortTag() == "!!merge" {
		return true
	}
	for _, child := range n.Content {
		if hasYAMLReference(child) {
			return true
		}
	}
	return false
}

func (y *agentYAML) encode() (string, error) {
	var b bytes.Buffer
	enc := yaml.NewEncoder(&b)
	enc.SetIndent(2)
	if enc.Encode(&y.doc) != nil || enc.Close() != nil {
		return "", ErrMask
	}
	return b.String(), ValidateTemplate(b.Bytes())
}

type agentTemplate struct {
	original, visible string
	hidden            map[string]*yaml.Node
	headerURLs        map[string]string
}

func maskTemplate(body string) (agentTemplate, error) {
	y, err := parseAgentYAML(body)
	if err != nil || strings.Contains(body, masked) {
		return agentTemplate{}, ErrMask
	}
	t := agentTemplate{original: body, visible: body, hidden: y.hidden, headerURLs: y.headerURLs}
	if len(y.hidden) == 0 {
		return t, nil
	}
	for path, v := range y.hidden {
		saved := *v
		t.hidden[path] = &saved
		*v = yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: masked}
	}
	t.visible, err = y.encode()
	if err != nil {
		return agentTemplate{}, ErrMask
	}
	return t, nil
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
	if strings.Count(body, masked) != len(t.hidden) {
		return "", errMoved
	}
	for path, saved := range t.hidden {
		v := y.hidden[path]
		if v == nil || v.Kind != yaml.ScalarNode || v.Value != masked || v.Anchor != "" {
			return "", errMoved
		}
		*v = *saved
	}
	if len(t.hidden) > 0 {
		// Check the bytes RenderConfig will see, including any strings the
		// YAML encoder rewrote while restoring a protected field.
		body, err = y.encode()
		if err != nil {
			return "", err
		}
	}
	// New provider URLs and inline payloads are allowed. The next read must
	// be able to mask them too, even near the template size limit.
	if len(y.hidden) > 0 {
		next, err := maskTemplate(body)
		if err != nil {
			return "", err
		}
		for path, url := range t.headerURLs {
			if dest, ok := next.headerURLs[path]; !ok || dest != url {
				return "", errors.New("keep the original URL of each provider with masked headers")
			}
		}
	}
	if !safeProviderURLs(body) {
		return "", errors.New("use each URL placeholder only as the complete url of its matching provider")
	}
	return body, nil
}

// RenderConfig substitutes URLs in the raw text, even inside comments and
// unrelated strings. Count only complete URLs in the matching provider fields.
// A fresh marker distinguishes a real substitution from YAML escape sequences.
func safeProviderURLs(body string) bool {
	want := strings.Count(body, PlaceholderProxyURL) + strings.Count(body, PlaceholderRulesURL) + strings.Count(body, PlaceholderRulesYAMLURL)
	if want == 0 {
		return true
	}
	nonce := vault.NewToken()
	proxy, txt, rules := nonce+"-proxy", nonce+"-text", nonce+"-yaml"
	rendered := RenderConfig(body, proxy, txt, rules, "proxier.example")
	var doc yaml.Node
	if yaml.Unmarshal(rendered, &doc) != nil || len(doc.Content) != 1 {
		return false
	}
	root := doc.Content[0]
	if root.Kind != yaml.MappingNode || root.Anchor != "" {
		return false
	}
	for i := 0; i < len(root.Content); i += 2 {
		kind, providers := root.Content[i].Value, root.Content[i+1]
		if providers.Kind != yaml.MappingNode || providers.Anchor != "" {
			continue
		}
		for j := 1; j < len(providers.Content); j += 2 {
			provider := providers.Content[j]
			if provider.Kind != yaml.MappingNode || provider.Anchor != "" {
				continue
			}
			for k := 0; k < len(provider.Content); k += 2 {
				field, val := provider.Content[k], provider.Content[k+1]
				if field.Value != "url" || val.Kind != yaml.ScalarNode || val.Anchor != "" {
					continue
				}
				if kind == "proxy-providers" && val.Value == proxy || kind == "rule-providers" && (val.Value == txt || val.Value == rules) {
					want--
				}
			}
		}
	}
	return want == 0
}
