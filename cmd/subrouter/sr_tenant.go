package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/discordwell/subrouter/internal/storepath"
	"github.com/discordwell/subrouter/internal/tenant"
)

// What sr tenant does, it does on the local state dir, but over the admin API of the hosted cmux while credentials are stored there.

// parseTenantArgs extracts positional args and the optional --server flag.
func (r srRunner) parseTenantArgs(name string, args []string, positional int) ([]string, srServerConfig, bool, error) {
	flags := optionsOf("tenant " + name)
	serverName := flags.String("server", "", "") // without it, the box that SUBROUTER_CODEX_SERVER names, then the local state dir
	args, err := parseFlagsAnywhere(flags, args)
	if err != nil {
		return nil, srServerConfig{}, false, err
	}
	if len(args) != positional {
		return nil, srServerConfig{}, false, r.usageError("tenant " + name)
	}
	if strings.TrimSpace(*serverName) != "" {
		if isLocalServerName(*serverName) {
			return args, srServerConfig{}, false, nil
		}
		server, err := r.resolveServer(*serverName)
		if err != nil {
			return nil, srServerConfig{}, false, err
		}
		return args, server, true, nil
	}
	server, remote, err := r.selectedRemoteServer()
	return args, server, remote, err
}

func localTenantRegistry() *tenant.Registry {
	return tenant.NewRegistry(storepath.StateDir())
}

type tenantAdminKeyView struct {
	Prefix    string    `json:"prefix"`
	CreatedAt time.Time `json:"createdAt"`
}

type tenantAdminView struct {
	ID        string               `json:"id"`
	Name      string               `json:"name"`
	CreatedAt time.Time            `json:"createdAt"`
	Keys      []tenantAdminKeyView `json:"keys"`
}

func (r srRunner) tenantCreate(ctx context.Context, args []string) error {
	positional, server, remote, err := r.parseTenantArgs("create", args, 1)
	if err != nil {
		return err
	}
	name := positional[0]
	if remote {
		var created struct {
			Tenant tenantAdminView `json:"tenant"`
			Key    string          `json:"key"`
		}
		body, _ := json.Marshal(map[string]string{"name": name})
		if err := r.tenantAdminRequest(ctx, server, http.MethodPost, "/_subrouter/tenants", body, &created); err != nil {
			return err
		}
		r.printTenantKeyOnce(server.Name, created.Tenant.ID, created.Tenant.Name, created.Key)
		return nil
	}
	created, key, err := localTenantRegistry().Create(name)
	if err != nil {
		return err
	}
	r.printTenantKeyOnce("local", created.ID, created.Name, key)
	if clientToken() == "" {
		fmt.Fprintln(r.out, tenantsAskForToken(r.programOrSubrouter()))
	}
	return nil
}

// tenantsAskForToken is for a server with tenants whose own programs have no token.
func tenantsAskForToken(program string) string {
	return fmt.Sprintf("Without a tenant's key this server asks everybody for a token, agents on this machine too. To give them one: %s config set token --from <file>, and start them again", program)
}

func (r srRunner) printTenantKeyOnce(where, id, name, key string) {
	fmt.Fprintf(r.out, "Created tenant %s (id %s) on %s\n", name, id, where)
	fmt.Fprintf(r.out, "Tenant key (shown once, store it now): %s\n", key)
	fmt.Fprintln(r.out, "Point clients at <server-url>/t/<tenant-key>")
}

func (r srRunner) tenantList(ctx context.Context, args []string) error {
	_, server, remote, err := r.parseTenantArgs("list", args, 0)
	if err != nil {
		return err
	}
	var views []tenantAdminView
	where := "local"
	if remote {
		where = server.Name
		if err := r.tenantAdminRequest(ctx, server, http.MethodGet, "/_subrouter/tenants", nil, &views); err != nil {
			return err
		}
	} else {
		tenants, err := localTenantRegistry().List()
		if err != nil {
			return err
		}
		for _, t := range tenants {
			view := tenantAdminView{ID: t.ID, Name: t.Name, CreatedAt: t.CreatedAt}
			for _, k := range t.Keys {
				view.Keys = append(view.Keys, tenantAdminKeyView{Prefix: k.Prefix, CreatedAt: k.CreatedAt})
			}
			views = append(views, view)
		}
	}
	if len(views) == 0 {
		fmt.Fprintf(r.out, "No tenants on %s. Run: %s tenant create <name>\n", where, r.programOrSubrouter())
		return nil
	}
	for _, view := range views {
		prefixes := make([]string, 0, len(view.Keys))
		for _, key := range view.Keys {
			prefixes = append(prefixes, key.Prefix+"…")
		}
		fmt.Fprintf(r.out, "%s\t%s\tkeys: %s\n", view.ID, view.Name, strings.Join(prefixes, ", "))
	}
	return nil
}

func (r srRunner) tenantKeyCreate(ctx context.Context, args []string) error {
	positional, server, remote, err := r.parseTenantArgs("key create", args, 1)
	if err != nil {
		return err
	}
	ref := positional[0]
	if remote {
		id, name, err := r.resolveRemoteTenant(ctx, server, ref)
		if err != nil {
			return err
		}
		var created struct {
			Tenant tenantAdminView `json:"tenant"`
			Key    string          `json:"key"`
		}
		if err := r.tenantAdminRequest(ctx, server, http.MethodPost, "/_subrouter/tenants/"+url.PathEscape(id)+"/keys", nil, &created); err != nil {
			return err
		}
		fmt.Fprintf(r.out, "New key for tenant %s (id %s) on %s\n", name, id, server.Name)
		fmt.Fprintf(r.out, "Tenant key (shown once, store it now): %s\n", created.Key)
		return nil
	}
	registry := localTenantRegistry()
	found, ok, err := registry.Find(ref)
	if err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("tenant %q not found", ref)
	}
	_, key, err := registry.CreateKey(found.ID)
	if err != nil {
		return err
	}
	fmt.Fprintf(r.out, "New key for tenant %s (id %s) on local\n", found.Name, found.ID)
	fmt.Fprintf(r.out, "Tenant key (shown once, store it now): %s\n", key)
	return nil
}

func (r srRunner) tenantKeyRevoke(ctx context.Context, args []string) error {
	positional, server, remote, err := r.parseTenantArgs("key revoke", args, 2)
	if err != nil {
		return err
	}
	ref, keyRef := positional[0], positional[1]
	if remote {
		id, name, err := r.resolveRemoteTenant(ctx, server, ref)
		if err != nil {
			return err
		}
		var result struct {
			Revoked int `json:"revoked"`
		}
		path := "/_subrouter/tenants/" + url.PathEscape(id) + "/keys/" + url.PathEscape(keyRef)
		if err := r.tenantAdminRequest(ctx, server, http.MethodDelete, path, nil, &result); err != nil {
			return err
		}
		fmt.Fprintf(r.out, "Revoked %d key(s) matching %s on tenant %s (%s)\n", result.Revoked, keyRef, name, server.Name)
		return nil
	}
	registry := localTenantRegistry()
	found, ok, err := registry.Find(ref)
	if err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("tenant %q not found", ref)
	}
	revoked, err := registry.RevokeKey(found.ID, keyRef)
	if err != nil {
		return err
	}
	fmt.Fprintf(r.out, "Revoked %d key(s) matching %s on tenant %s (local)\n", revoked, keyRef, found.Name)
	return nil
}

func (r srRunner) resolveRemoteTenant(ctx context.Context, server srServerConfig, ref string) (id, name string, err error) {
	var views []tenantAdminView
	if err := r.tenantAdminRequest(ctx, server, http.MethodGet, "/_subrouter/tenants", nil, &views); err != nil {
		return "", "", err
	}
	for _, view := range views {
		if view.ID == ref || strings.EqualFold(view.Name, ref) {
			return view.ID, view.Name, nil
		}
	}
	return "", "", fmt.Errorf("tenant %q not found on server %s", ref, server.Name)
}

func (r srRunner) tenantAdminRequest(ctx context.Context, server srServerConfig, method, path string, body []byte, out any) error {
	res, err := r.doServerAdmin(ctx, server, serverAdminCall{method: method, path: path, body: body, header: http.Header{"Content-Type": {"application/json"}},
		timeout: 15 * time.Second, protected: true})
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode < 200 || res.StatusCode >= 300 {
		message, _ := io.ReadAll(io.LimitReader(res.Body, 4096))
		return redactServerRequestError(fmt.Errorf("tenant admin request failed: %s: %s", res.Status, strings.TrimSpace(string(message))), server)
	}
	if out == nil {
		return nil
	}
	return json.NewDecoder(res.Body).Decode(out)
}
