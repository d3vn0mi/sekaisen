package openclaw

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
)

// readMethods are the only gateway methods ReadCall sends. None starts a
// turn, changes a session or a task, or needs more than operator.read.
var readMethods = []string{"sessions.list", "tasks.list", "sessions.describe"}

// ReadMethods returns the methods ReadCall allows.
func ReadMethods() []string { return slices.Clone(readMethods) }

// ReadCall sends one read-only request and returns the answer's payload.
// A method outside ReadMethods is refused before anything is sent. It is
// for tools that look at a gateway without driving it.
func (a *Adapter) ReadCall(ctx context.Context, method string, params any) (json.RawMessage, error) {
	if !slices.Contains(readMethods, method) {
		return nil, fmt.Errorf("openclaw: %s is not a read-only method; ReadCall sends only %v", method, readMethods)
	}
	return a.c.call(ctx, method, params, callOptions{})
}

// Hello is what the gateway stated in its hello-ok.
type Hello struct {
	// Protocol is the protocol version the gateway accepted.
	Protocol int
	// Scopes are the operator scopes it granted.
	Scopes []string
	// ServerVersion is the gateway's own version.
	ServerVersion string
}

// Hello returns the hello-ok of the live connection, and false while there
// is no connection.
func (a *Adapter) Hello() (Hello, bool) {
	a.c.mu.Lock()
	defer a.c.mu.Unlock()
	h := a.c.hello
	if h == nil {
		return Hello{}, false
	}
	return Hello{Protocol: h.Protocol, Scopes: slices.Clone(h.Auth.Scopes), ServerVersion: h.Server.Version}, true
}

// DeviceID returns the id of the device identity, creating the identity
// file when there is none.
func (a *Adapter) DeviceID() (string, error) {
	id, err := loadOrCreateIdentity(a.c.identityPath)
	if err != nil {
		return "", err
	}
	return id.deviceID, nil
}
