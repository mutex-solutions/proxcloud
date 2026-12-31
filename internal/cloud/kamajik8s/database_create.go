package kamajik8s

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
)

var errDatabaseCreate = errors.New("kubernetes api: database object creation not confirmed")

// CreateDatabaseObject creates either the empty ownership marker or the Argo
// Application. No server-side apply, redirect, conflict adoption or readback.
func (c *Client) CreateDatabaseObject(ctx context.Context, obj map[string]any) (map[string]any, error) {
	if obj["kind"] != "Secret" && obj["kind"] != "Application" {
		return nil, errDatabaseCreate
	}
	return c.CreateManagedObject(ctx, obj)
}

// CreateManagedObject is the common, create-only transport for a portal-owned
// Secret, Application or admission rule. Callers verify ownership and scope.
func (c *Client) CreateManagedObject(ctx context.Context, obj map[string]any) (map[string]any, error) {
	meta, _ := obj["metadata"].(map[string]any)
	ns, name := strValue(meta["namespace"]), strValue(meta["name"])
	if !storeClaimNamespace.MatchString(name) || meta["uid"] != nil || meta["resourceVersion"] != nil {
		return nil, errDatabaseCreate
	}
	var path string
	switch {
	case storeClaimNamespace.MatchString(ns) && obj["apiVersion"] == "argoproj.io/v1alpha1" && obj["kind"] == "Application":
		path = fmt.Sprintf(pathApplications, ns)
	case storeClaimNamespace.MatchString(ns) && obj["apiVersion"] == "v1" && obj["kind"] == "Secret":
		path = fmt.Sprintf(pathSecrets, ns)
	case meta["namespace"] == nil && obj["apiVersion"] == "admissionregistration.k8s.io/v1" && obj["kind"] == "ValidatingAdmissionPolicy":
		path = "/apis/admissionregistration.k8s.io/v1/validatingadmissionpolicies"
	case meta["namespace"] == nil && obj["apiVersion"] == "admissionregistration.k8s.io/v1" && obj["kind"] == "ValidatingAdmissionPolicyBinding":
		path = "/apis/admissionregistration.k8s.io/v1/validatingadmissionpolicybindings"
	default:
		return nil, errDatabaseCreate
	}
	endpoint, err := c.createURL(path)
	if err != nil {
		return nil, errDatabaseCreate
	}
	body, err := json.Marshal(obj)
	if err != nil {
		return nil, errDatabaseCreate
	}
	raw, err := c.postCreated(ctx, endpoint, body, maxAnswer)
	var created map[string]any
	if err != nil || decodeServiceInventory(raw, &created) != nil || ctx.Err() != nil {
		return nil, errDatabaseCreate
	}
	got, _ := created["metadata"].(map[string]any)
	if created["kind"] != obj["kind"] || created["apiVersion"] != obj["apiVersion"] || got["name"] != name || got["namespace"] != meta["namespace"] ||
		!storeClaimUUID(strValue(got["uid"])) || strValue(got["resourceVersion"]) == "" || got["deletionTimestamp"] != nil {
		return nil, errDatabaseCreate
	}
	return created, nil
}
