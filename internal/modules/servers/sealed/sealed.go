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

func genAAD(id int64, key string) string      { return fmt.Sprintf("server:%d:gen:%s", id, key) }
func paramsAAD(id int64) string               { return fmt.Sprintf("server:%d:params", id) }
func endpointAAD(id int64, key string) string { return fmt.Sprintf("server:%d:endpoint:%s", id, key) }
func depParamsAAD(id int64) string            { return fmt.Sprintf("deployment:%d:params", id) }
func fileAAD(id int64, path string) string    { return fmt.Sprintf("deployment:%d:file:%s", id, path) }
func rolloutAAD(id int64, pos int) string     { return fmt.Sprintf("rollout:%d:item:%d:params", id, pos) }

func sealJSON(v *vault.Vault, aad string, val any) []byte {
	b, _ := json.Marshal(val)
	return v.Seal(b, aad)
}
func openJSON[T any](v *vault.Vault, aad, what string, blob []byte) (out T, err error) {
	b, err := v.Open(blob, aad)
	if err != nil {
		return out, fmt.Errorf("open %s: %w", what, err)
	}
	return out, json.Unmarshal(b, &out)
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
			b = r.Pending
			if len(b) == 0 {
				continue
			}
		}
		s, err := v.OpenString(b, genAAD(serverID, r.Key))
		if err != nil {
			return nil, fmt.Errorf("open %s value %q of server %d: %w", kind, r.Key, serverID, err)
		}
		out[r.Key] = s
	}
	return out, nil
}

func SealGen(v *vault.Vault, serverID int64, key, value string) []byte {
	return v.SealString(value, genAAD(serverID, key))
}
func OpenGenerated(v *vault.Vault, serverID int64, rows []store.GeneratedValue) (map[string]string, error) {
	return openGenRows(v, serverID, rows, "generated", false)
}
func OpenPending(v *vault.Vault, serverID int64, rows []store.GeneratedValue) (map[string]string, error) {
	return openGenRows(v, serverID, rows, "pending", true)
}
func SealParams(v *vault.Vault, serverID int64, secret map[string]string) []byte {
	return sealMap(v, paramsAAD(serverID), secret)
}
func OpenParams(v *vault.Vault, serverID int64, blob []byte) (map[string]string, error) {
	return openMap(v, paramsAAD(serverID), fmt.Sprintf("parameters of server %d", serverID), blob)
}
func SealRolloutParams(v *vault.Vault, rolloutID int64, pos int, secret map[string]string) []byte {
	return sealMap(v, rolloutAAD(rolloutID, pos), secret)
}
func OpenRolloutParams(v *vault.Vault, rolloutID int64, pos int, blob []byte) (map[string]string, error) {
	return openMap(v, rolloutAAD(rolloutID, pos), fmt.Sprintf("parameters of rollout %d item %d", rolloutID, pos), blob)
}
func SealFile(v *vault.Vault, depID int64, path string, content []byte) []byte {
	return v.Seal(content, fileAAD(depID, path))
}
func OpenFile(v *vault.Vault, depID int64, path string, blob []byte) ([]byte, error) {
	b, err := v.Open(blob, fileAAD(depID, path))
	if err != nil {
		return nil, fmt.Errorf("open file %s of deployment %d: %w", path, depID, err)
	}
	return b, nil
}

type DeploymentSecrets struct{ Params, Gen map[string]string }
type depSecretsPayload struct {
	V      int               `json:"v"`
	Params map[string]string `json:"params,omitempty"`
	Gen    map[string]string `json:"gen,omitempty"`
}

func SealDeploymentSecrets(v *vault.Vault, depID int64, s DeploymentSecrets) []byte {
	if len(s.Params) == 0 && len(s.Gen) == 0 {
		return nil
	}
	return sealJSON(v, depParamsAAD(depID), depSecretsPayload{V: 2, Params: s.Params, Gen: s.Gen})
}
func OpenDeploymentSecrets(v *vault.Vault, depID int64, blob []byte) (DeploymentSecrets, error) {
	out := DeploymentSecrets{Params: map[string]string{}, Gen: map[string]string{}}
	if len(blob) == 0 {
		return out, nil
	}
	b, err := v.Open(blob, depParamsAAD(depID))
	if err != nil {
		return out, fmt.Errorf("open parameters of deployment %d: %w", depID, err)
	}
	var cur depSecretsPayload
	if err := json.Unmarshal(b, &cur); err == nil && cur.V == 2 {
		maps.Copy(out.Params, cur.Params)
		maps.Copy(out.Gen, cur.Gen)
		return out, nil
	}
	return out, json.Unmarshal(b, &out.Params)
}

type endpointSecret struct {
	Credential string            `json:"credential"`
	Params     map[string]string `json:"params"`
}

func SealEndpoint(v *vault.Vault, serverID int64, key, cred string, params map[string]string) []byte {
	return sealJSON(v, endpointAAD(serverID, key), endpointSecret{cred, params})
}
func OpenEndpoint(v *vault.Vault, r store.EndpointRow) (endpoint.Endpoint, error) {
	s, err := openJSON[endpointSecret](v, endpointAAD(r.ServerID, r.Key), fmt.Sprintf("endpoint %q of server %d", r.Key, r.ServerID), r.Secret)
	if err != nil {
		return endpoint.Endpoint{}, err
	}
	return endpoint.Endpoint{Key: r.Key, Type: r.Type, Host: r.Host, Port: r.Port, Credential: s.Credential, Params: s.Params, DisplayName: r.DisplayName}, nil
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
		out[i] = endpoint.Endpoint{
			Key: e.Key, Type: e.Type, Host: e.Host, Port: e.Port, Credential: e.Credential, Params: e.Params,
			DisplayName: endpoint.DisplayName(flag, countryName, number, e.Key, len(rendered) > 1),
		}
	}
	return out, nil
}
func SealEndpoints(v *vault.Vault, serverID int64, eps []endpoint.Endpoint) []store.EndpointRow {
	rows := make([]store.EndpointRow, len(eps))
	for i, e := range eps {
		rows[i] = store.EndpointRow{ServerID: serverID, Key: e.Key, Type: e.Type, Host: e.Host, Port: e.Port, Position: i, DisplayName: e.DisplayName,
			Secret: SealEndpoint(v, serverID, e.Key, e.Credential, e.Params)}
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
func OpenEndpoints(v *vault.Vault, rows []store.EndpointRow) ([]endpoint.Endpoint, error) {
	out := make([]endpoint.Endpoint, len(rows))
	for i, r := range rows {
		e, err := OpenEndpoint(v, r)
		if err != nil {
			return nil, err
		}
		out[i] = e
	}
	return out, nil
}
