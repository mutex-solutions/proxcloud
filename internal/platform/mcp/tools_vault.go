package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"regexp"
	"slices"

	"github.com/mutex-solutions/proxcloud/pkg/auth"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

const (
	// VaultMetadataClient is the single customer client allowed to use this tool.
	VaultMetadataClient = clientID
	vaultToolName       = "get_vault_metadata"
	vaultToolPath       = "/api/v1/project/{id}/vault/metadata"
)

type vaultToolKey struct{}

// VaultMetadataCaller recognizes only our fixed tool, not every call that
// bypasses console azp binding in the generic MCP dispatch middleware.
func VaultMetadataCaller(ctx context.Context, rc *httpx.RequestContext) bool {
	return auth.IsMCPDispatch(ctx) && ctx.Value(vaultToolKey{}) == true && rc != nil && rc.Sub != "" && rc.Issuer != "" &&
		rc.Azp == clientID && slices.Contains(rc.Audience, clientID) && rc.SSOScope && !rc.PAT && rc.ProjectToken == nil && rc.SigV4KeyID == ""
}

var vaultToolSelector = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,128}$`)
var errVaultArguments = errors.New("expected only project id, serviceId and location identifiers")

// Do not let the generic map decoder silently choose the last of two targets.
func vaultArguments(raw []byte) (map[string]any, error) {
	if len(raw) > 2048 {
		return nil, errVaultArguments
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	if first, err := d.Token(); err != nil || first != json.Delim('{') {
		return nil, errVaultArguments
	}
	args := map[string]any{}
	for d.More() {
		key, err := d.Token()
		name, ok := key.(string)
		var value string
		if err != nil || !ok || len(args) >= 3 || args[name] != nil || d.Decode(&value) != nil {
			return nil, errVaultArguments
		}
		args[name] = value
	}
	if last, err := d.Token(); err != nil || last != json.Delim('}') || d.Decode(new(any)) != io.EOF {
		return nil, errVaultArguments
	}
	return args, nil
}

func validVaultTool(d toolDef, args map[string]any) bool {
	if d.name != vaultToolName || d.method != http.MethodGet || d.path != vaultToolPath || len(args) != 3 {
		return false
	}
	for _, k := range []string{"id", "serviceId", "location"} {
		value, _ := args[k].(string)
		if !vaultToolSelector.MatchString(value) {
			return false
		}
	}
	return true
}

// A future REST response extension or an error page must never become a
// free-form tool result. Re-encode only the four bounded integer counters.
func vaultToolResponse(status int, body []byte) (int, []byte, error) {
	if status < 400 && status != http.StatusOK {
		return http.StatusServiceUnavailable, nil, nil
	}
	if status != http.StatusOK {
		return status, nil, nil
	}
	var result struct {
		Data map[string]*int `json:"data"`
	}
	if len(body) > 1024 || json.Unmarshal(body, &result) != nil || len(result.Data) != 4 {
		return http.StatusServiceUnavailable, nil, nil
	}
	for k, max := range map[string]int{"secretCount": 100, "secretLimit": 100, "keyCount": 10, "keyLimit": 10} {
		if n := result.Data[k]; n == nil || *n < 0 || *n > max {
			return http.StatusServiceUnavailable, nil, nil
		}
	}
	if *result.Data["keyLimit"] == 0 || *result.Data["secretLimit"] == 0 {
		return http.StatusServiceUnavailable, nil, nil
	}
	b, err := json.Marshal(result)
	return status, b, err
}
