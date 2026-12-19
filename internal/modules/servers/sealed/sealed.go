// Package sealed seals and opens servers secrets under domain-specific AADs.
package sealed

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"strings"

	"github.com/tikhonp/proxier/internal/modules/servers/endpoint"
	"github.com/tikhonp/proxier/internal/modules/servers/render"
	"github.com/tikhonp/proxier/internal/modules/servers/store"
	"github.com/tikhonp/proxier/internal/platform/vault"
)

type (
	DeploymentSecrets struct{ Params, Gen map[string]string }
	depSecretsPayload struct {
		V      int               `json:"v"`
		Params map[string]string `json:"params,omitempty"`
		Gen    map[string]string `json:"gen,omitempty"`
	}
	endpointSecret struct {
		Credential string            `json:"credential"`
		Params     map[string]string `json:"params"`
	}
)

func sealJSON(v *vault.Vault, aad string, val any) []byte {
	b, _ := json.Marshal(val)
	return v.Seal(b, aad)
}
func openJSON[T any](v *vault.Vault, aad, what string, blob []byte) (out T, err error) {
	b, err := v.Open(blob, aad)
	if err != nil {
		return out, fmt.Errorf("open %s: %w", what, err)
	}
	err = json.Unmarshal(b, &out)
	return out, err
}
func sealMap(v *vault.Vault, aad string, m map[string]string) []byte {
	if len(m) == 0 {
		return nil
	}
	return sealJSON(v, aad, m)
}
func openMap(v *vault.Vault, aad, what string, blob []byte) (map[string]string, error) {
	if len(blob) == 0 {
		return map[string]string{}, nil
	}
	out, err := openJSON[map[string]string](v, aad, what, blob)
	if err == nil && out == nil {
		out = map[string]string{}
	}
	return out, err
}
func openGenRows(v *vault.Vault, serverID int64, rows []store.GeneratedValue, kind string, pending bool) (map[string]string, error) {
	out := make(map[string]string, len(rows))
	for _, r := range rows {
		b := r.Value
		if pending {
			if b = r.Pending; len(b) == 0 {
				continue
			}
		}
		s, err := v.OpenString(b, fmt.Sprintf("server:%d:gen:%s", serverID, r.Key))
		if err != nil {
			return nil, fmt.Errorf("open %s value %q of server %d: %w", kind, r.Key, serverID, err)
		}
		out[r.Key] = s
	}
	return out, nil
}

func SealGen(v *vault.Vault, id int64, key, value string) []byte {
	return v.SealString(value, fmt.Sprintf("server:%d:gen:%s", id, key))
}
func OpenGenerated(v *vault.Vault, id int64, rows []store.GeneratedValue) (map[string]string, error) {
	return openGenRows(v, id, rows, "generated", false)
}
func OpenPending(v *vault.Vault, id int64, rows []store.GeneratedValue) (map[string]string, error) {
	return openGenRows(v, id, rows, "pending", true)
}
func SealParams(v *vault.Vault, id int64, secret map[string]string) []byte {
	return sealMap(v, fmt.Sprintf("server:%d:params", id), secret)
}
func OpenParams(v *vault.Vault, id int64, blob []byte) (map[string]string, error) {
	return openMap(v, fmt.Sprintf("server:%d:params", id), fmt.Sprintf("parameters of server %d", id), blob)
}
func SealRolloutParams(v *vault.Vault, id int64, pos int, secret map[string]string) []byte {
	return sealMap(v, fmt.Sprintf("rollout:%d:item:%d:params", id, pos), secret)
}
func OpenRolloutParams(v *vault.Vault, id int64, pos int, blob []byte) (map[string]string, error) {
	return openMap(v, fmt.Sprintf("rollout:%d:item:%d:params", id, pos), fmt.Sprintf("parameters of rollout %d item %d", id, pos), blob)
}
func SealFile(v *vault.Vault, depID int64, path string, content []byte) []byte {
	return v.Seal(content, fmt.Sprintf("deployment:%d:file:%s", depID, path))
}
func OpenFile(v *vault.Vault, depID int64, path string, blob []byte) ([]byte, error) {
	b, err := v.Open(blob, fmt.Sprintf("deployment:%d:file:%s", depID, path))
	if err != nil {
		return nil, fmt.Errorf("open file %s of deployment %d: %w", path, depID, err)
	}
	return b, nil
}
func SealDeploymentSecrets(v *vault.Vault, depID int64, s DeploymentSecrets) []byte {
	if len(s.Params) == 0 && len(s.Gen) == 0 {
		return nil
	}
	return sealJSON(v, fmt.Sprintf("deployment:%d:params", depID), depSecretsPayload{2, s.Params, s.Gen})
}
func OpenDeploymentSecrets(v *vault.Vault, depID int64, blob []byte) (DeploymentSecrets, error) {
	out := DeploymentSecrets{Params: map[string]string{}, Gen: map[string]string{}}
	if len(blob) == 0 {
		return out, nil
	}
	b, err := v.Open(blob, fmt.Sprintf("deployment:%d:params", depID))
	if err != nil {
		return out, fmt.Errorf("open parameters of deployment %d: %w", depID, err)
	}
	var cur depSecretsPayload
	if err := json.Unmarshal(b, &cur); err == nil && cur.V == 2 {
		maps.Copy(out.Params, cur.Params)
		maps.Copy(out.Gen, cur.Gen)
		return out, nil
	}
	err = json.Unmarshal(b, &out.Params)
	return out, err
}
func OpenEndpoint(v *vault.Vault, r store.EndpointRow) (endpoint.Endpoint, error) {
	s, err := openJSON[endpointSecret](v, fmt.Sprintf("server:%d:endpoint:%s", r.ServerID, r.Key), fmt.Sprintf("endpoint %q of server %d", r.Key, r.ServerID), r.Secret)
	return endpoint.Endpoint{Key: r.Key, Type: r.Type, Host: r.Host, Port: r.Port, Credential: s.Credential, Params: s.Params, DisplayName: r.DisplayName}, err
}
func OpenEndpoints(v *vault.Vault, rows []store.EndpointRow) ([]endpoint.Endpoint, error) {
	out := make([]endpoint.Endpoint, len(rows))
	for i, r := range rows {
		var err error
		if out[i], err = OpenEndpoint(v, r); err != nil {
			return nil, err
		}
	}
	return out, nil
}
func Endpoints(rendered []render.RenderedEndpoint, flag, countryName string, number int) ([]endpoint.Endpoint, error) {
	if len(rendered) == 0 {
		return nil, errors.New("the template declares no endpoint")
	}
	out := make([]endpoint.Endpoint, len(rendered))
	for i, e := range rendered {
		t, ok := endpoint.Lookup(e.Type)
		if !ok {
			return nil, fmt.Errorf("endpoint %q has the unknown type %q", e.Key, e.Type)
		}
		if problems := t.Check(e); len(problems) > 0 {
			return nil, fmt.Errorf("endpoint %q: %s", e.Key, strings.Join(problems, "; "))
		}
		out[i] = endpoint.Endpoint{Key: e.Key, Type: e.Type, Host: e.Host, Port: e.Port, Credential: e.Credential, Params: e.Params, DisplayName: endpoint.DisplayName(flag, countryName, number, e.Key, len(rendered) > 1)}
	}
	return out, nil
}
func SealEndpoints(v *vault.Vault, serverID int64, eps []endpoint.Endpoint) []store.EndpointRow {
	rows := make([]store.EndpointRow, len(eps))
	for i, e := range eps {
		rows[i] = store.EndpointRow{ServerID: serverID, Key: e.Key, Type: e.Type, Host: e.Host, Port: e.Port, Position: i, DisplayName: e.DisplayName,
			Secret: sealJSON(v, fmt.Sprintf("server:%d:endpoint:%s", serverID, e.Key), endpointSecret{e.Credential, e.Params})}
	}
	return rows
}
func EndpointRows(v *vault.Vault, serverID int64, rendered []render.RenderedEndpoint, flag, countryName string, number int) ([]store.EndpointRow, error) {
	eps, err := Endpoints(rendered, flag, countryName, number)
	if err != nil {
		return nil, err
	}
	return SealEndpoints(v, serverID, eps), nil
}
