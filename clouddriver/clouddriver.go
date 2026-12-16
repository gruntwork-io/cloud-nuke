// Package clouddriver is cloud-nuke's driver client. It runs a cloud driver: a separate process that
// lists and deletes one cloud's resources and speaks its protocol as JSON-RPC over standard input
// and output. cloud-nuke uses one behind some of its own resource types, so a user sees the same
// commands, config and report whichever code deletes a type.
//
// The driver is switched on per cloud by an environment variable naming its binary, EnvVar(cloud).
// Without it, cloud-nuke runs its own code for every type.
package clouddriver

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"

	"github.com/aws/smithy-go"

	"github.com/gruntwork-io/cloud-nuke/logging"
)

// EnvVar is the environment variable that names cloud's driver binary, such as CLOUD_NUKE_DRIVER_AWS.
func EnvVar(cloud string) string { return "CLOUD_NUKE_DRIVER_" + strings.ToUpper(cloud) }

// Path is the driver binary for cloud, such as "aws", or "" when cloud-nuke should use its own code.
func Path(cloud string) string { return os.Getenv(EnvVar(cloud)) }

// Resource is one resource a list returned, with the common fields every driver reports. It has
// four identities: ID is the driver's address for it, such as aws/AWS::EC2::VPC/us-east-1/vpc-0abc,
// which every driver call takes; NativeID is what the cloud's own API calls it, such as vpc-0abc,
// which cloud-nuke reports; UID names this incarnation and is never reused, so a delete checks it;
// Name is a label from the type's name property, which names_regex matches unless an option says
// otherwise.
type Resource struct {
	ID                 string            `json:"id"`
	NativeID           string            `json:"nativeId"`
	Type               string            `json:"type"`
	Scope              string            `json:"scope"`
	Name               string            `json:"name"`
	UID                string            `json:"uid"`
	CreatedAt          *time.Time        `json:"createdAt"`
	Tags               map[string]string `json:"tags"`
	Deletable          bool              `json:"deletable"`
	NotDeletableReason string            `json:"notDeletableReason"`
	Liftable           bool              `json:"liftable"`
	// References are the other resources this one names, by their driver IDs.
	References []Reference `json:"references"`
	// Properties is the cloud's own description of the resource, when the list asked for it.
	Properties json.RawMessage `json:"properties"`
	// ReadError says why the driver could not read a resource its list found. Its name, tags,
	// creation time, uid and properties are then unknown rather than empty.
	ReadError *Error `json:"readError"`
}

// Reference is one resource another names, and the property that names it.
type Reference struct {
	ID       string `json:"id"`
	Property string `json:"property"`
}

// Property reads a dotted path, such as Status.Code, out of r's properties, or nil when it holds
// nothing there.
func (r Resource) Property(path string) any {
	var v any
	if json.Unmarshal(r.Properties, &v) != nil {
		return nil
	}
	for _, k := range strings.Split(path, ".") {
		m, ok := v.(map[string]any)
		if !ok {
			return nil
		}
		v = m[k]
	}
	return v
}

// Scope is how a list went in one scope: ok, disabled, or unknown when it could not be read.
type Scope struct {
	Scope  string `json:"scope"`
	Status string `json:"status"`
	// Reason says why a scope is disabled, and whether it can still hold resources: only notOffered
	// means it cannot.
	Reason string `json:"reason"`
	Error  *Error `json:"error"`
}

// DeleteResult is how one ID's delete ended: deleted, alreadyGone, scheduled or error.
type DeleteResult struct {
	ID     string `json:"id"`
	Status string `json:"status"`
	Error  *Error `json:"error"`
}

// Error is a driver's error, sorted into one of the protocol's kinds.
type Error struct {
	Kind      string `json:"kind"`
	Message   string `json:"message"`
	CloudCode string `json:"cloudCode"`
}

func (e *Error) Error() string { return e.Kind + ": " + e.Message }

// ErrorCode is the code cloud-nuke's error checks, such as util.IsWarningError, read from e on any
// cloud: the cloud's own code, except for a dependency or a throttle, which the driver may tell from
// a message whose code says neither. Those read as AWS's codes for them, the ones the checks know,
// so a delete that fails for a dependency still warns, and a throttle still pauses the run.
func (e *Error) ErrorCode() string {
	switch e.Kind {
	case "dependencyViolation":
		return "DependencyViolation"
	case "throttled":
		return "ThrottlingException"
	}
	if e.CloudCode != "" {
		return e.CloudCode
	}
	return e.Kind
}

// ErrorMessage and ErrorFault complete smithy.APIError, the interface cloud-nuke's error checks read.
func (e *Error) ErrorMessage() string          { return e.Message }
func (e *Error) ErrorFault() smithy.ErrorFault { return smithy.FaultUnknown }

// Client is one running driver, configured for one target: an AWS account or a Google Cloud project.
// It is safe for concurrent use.
type Client struct {
	in io.WriteCloser
	// writing serializes requests on in. It is never held with mu, so a write that waits for the
	// driver to read its input never stops read from taking the driver's answers.
	writing sync.Mutex

	typesCache

	mu      sync.Mutex
	next    int
	pending map[int]chan response
	items   map[int][]Resource
	err     error
}

type response struct {
	Result json.RawMessage `json:"result"`
	Error  *struct {
		Message string `json:"message"`
		Data    *Error `json:"data"`
	} `json:"error"`
}

// handshakeTimeout bounds how long Open waits for a driver to answer configure, so one that never
// answers cannot hold Open forever.
var handshakeTimeout = 2 * time.Minute

var (
	openMu sync.Mutex
	open   = map[string]*Client{}
	// failed holds why a driver could not start or be configured, so the run's other types and
	// regions get the same error rather than each starting a driver of its own.
	failed = map[string]error{}
)

// Open returns the driver at path configured for target, starting it on first use, or again once
// it has exited. A run shares one process per cloud and target across every region and type.
func Open(ctx context.Context, path, target string) (*Client, error) {
	openMu.Lock()
	defer openMu.Unlock()
	key := path + "\x00" + target
	if err, ok := failed[key]; ok {
		return nil, err
	}
	if d, ok := open[key]; ok && d.running() {
		return d, nil
	}
	d, err := start(path)
	if err != nil {
		failed[key] = err
		return nil, err
	}
	// Reading, deleting and turning off a protection before a delete, as cloud-nuke's own code does
	// for some types, are all it needs; the driver refuses anything else for the session.
	// Update is only for stamping a first-seen tag on a type the driver cannot date, and for clearing
	// what keeps a resource from being deleted, as a policy that bounds a role's permissions.
	params := map[string]any{"protocolVersion": "1", "target": target, "levels": []string{"read", "update", "delete", "lift"}, "caller": "cloud-nuke"}
	handshake, cancel := context.WithTimeout(ctx, handshakeTimeout)
	defer cancel()
	if err := d.call(handshake, "configure", params, nil); err != nil {
		// Closing its input stops the driver.
		_ = d.in.Close()
		err = fmt.Errorf("configuring the cloud driver for %s: %w", target, err)
		// A configure that ran out of time, the caller's or the handshake's, may work on another try,
		// so only a failure that does not depend on the time is kept.
		if handshake.Err() == nil {
			failed[key] = err
		}
		return nil, err
	}
	open[key] = d
	return d, nil
}

// running reports whether d's process is still answering.
func (d *Client) running() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.err == nil
}

func start(path string) (*Client, error) {
	// The driver lives for the run, not for the call that happens to start it.
	cmd := exec.CommandContext(context.Background(), path)
	in, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("starting the cloud driver %s: %w", path, err)
	}
	d := &Client{in: in, pending: map[int]chan response{}, items: map[int][]Resource{}}
	// The driver's own log is cloud-nuke's debug output, not the user's.
	logged := make(chan struct{})
	go func() {
		defer close(logged)
		s := bufio.NewScanner(stderr)
		for s.Scan() {
			logging.Debugf("[cloud driver] %s", s.Text())
		}
		// A line too long to scan ends the log, but the rest is still read, or the driver would
		// block on its next write.
		_, _ = io.Copy(io.Discard, stderr)
	}()
	// The driver exits when its standard input closes, which happens when cloud-nuke exits. Wait
	// closes the pipes, so it waits until both are read to the end, or it could drop an answer the
	// driver wrote just before it exited.
	go func() {
		d.read(out)
		<-logged
		_ = cmd.Wait()
	}()
	return d, nil
}

// read hands each answer to the call waiting for it, and keeps each list.item for its list.
func (d *Client) read(out io.Reader) {
	s := bufio.NewScanner(out)
	s.Buffer(make([]byte, 1<<20), 64<<20)
	for s.Scan() {
		var m struct {
			ID     *int            `json:"id"`
			Method string          `json:"method"`
			Params json.RawMessage `json:"params"`
			response
		}
		if json.Unmarshal(s.Bytes(), &m) != nil {
			continue
		}
		d.mu.Lock()
		switch {
		case m.ID != nil:
			if ch, ok := d.pending[*m.ID]; ok {
				delete(d.pending, *m.ID)
				ch <- m.response
			}
		case m.Method == "list.item":
			var item struct {
				RequestID int      `json:"requestId"`
				Resource  Resource `json:"resource"`
			}
			if json.Unmarshal(m.Params, &item) != nil {
				break
			}
			// An item for a request no longer waiting, as one its caller gave up on, is dropped.
			if _, waiting := d.pending[item.RequestID]; waiting {
				d.items[item.RequestID] = append(d.items[item.RequestID], item.Resource)
			}
		}
		d.mu.Unlock()
	}
	d.mu.Lock()
	d.err = errors.New("the cloud driver exited")
	for id, ch := range d.pending {
		delete(d.pending, id)
		close(ch)
	}
	d.mu.Unlock()
	// If reading stopped at a line too long to scan, the driver is stopped and the rest of its output
	// is still read, so it never blocks on a write and Wait can return.
	_ = d.in.Close()
	_, _ = io.Copy(io.Discard, out)
}

// call sends one request and waits for its answer, decoding the result into out.
func (d *Client) call(ctx context.Context, method string, params, out any) error {
	_, err := d.request(ctx, method, params, out)
	return err
}

func (d *Client) request(ctx context.Context, method string, params, out any) (int, error) {
	ch := make(chan response, 1)
	d.mu.Lock()
	if d.err != nil {
		d.mu.Unlock()
		return 0, d.err
	}
	d.next++
	id := d.next
	d.pending[id] = ch
	d.mu.Unlock()
	line, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": id, "method": method, "params": params})
	if err == nil {
		d.writing.Lock()
		// A request whose caller gave up while it waited to write is not sent.
		if err = ctx.Err(); err == nil {
			_, err = d.in.Write(append(line, '\n'))
		}
		d.writing.Unlock()
	}
	if err != nil {
		d.forget(id)
		return id, err
	}
	select {
	case <-ctx.Done():
		d.forget(id)
		return id, ctx.Err()
	case r, ok := <-ch:
		if !ok {
			return id, errors.New("the cloud driver exited before it answered")
		}
		if r.Error != nil {
			if r.Error.Data != nil && r.Error.Data.Kind != "" {
				return id, &Error{Kind: r.Error.Data.Kind, Message: r.Error.Message, CloudCode: r.Error.Data.CloudCode}
			}
			return id, errors.New(r.Error.Message)
		}
		if out != nil {
			return id, json.Unmarshal(r.Result, out)
		}
		return id, nil
	}
}

// forget drops a request its caller no longer waits for, with any list items it holds.
func (d *Client) forget(id int) {
	d.mu.Lock()
	defer d.mu.Unlock()
	delete(d.pending, id)
	delete(d.items, id)
}

// List lists typ in scopes, such as region names, or "all", with each resource's properties when
// includeProperties is set. It returns every resource read, and the scopes the driver could not read, which
// hold resources the run cannot see.
func (d *Client) List(ctx context.Context, typ string, scopes any, includeProperties bool) ([]Resource, []Scope, error) {
	var result struct {
		Scopes []Scope `json:"scopes"`
	}
	params := map[string]any{"type": typ, "scopes": scopes}
	if includeProperties {
		params["includeProperties"] = true
	}
	id, err := d.request(ctx, "list", params, &result)
	d.mu.Lock()
	found := d.items[id]
	delete(d.items, id)
	d.mu.Unlock()
	if err != nil {
		return nil, nil, err
	}
	var unread []Scope
	disabled := map[string][]string{}
	for _, sc := range result.Scopes {
		switch {
		case unreadStatus(sc.Status):
			unread = append(unread, sc)
		case sc.Status == "disabled":
			disabled[sc.Reason] = append(disabled[sc.Reason], sc.Scope)
		}
	}
	for reason, scopes := range disabled {
		logDisabled(typ, reason, scopes)
	}
	return found, unread, nil
}

// logDisabled says, once for a list, that the driver could not list typ in scopes, for reason. The
// driver lists nothing in a disabled scope. One where the cloud does not offer the type holds
// nothing, and one whose Google API is off is skipped quietly, as cloud-nuke's own GCP types skip
// it. Any other, such as a region where Cloud Control does not serve the type, may hold resources the
// run cannot see, so a person is told.
func logDisabled(typ, reason string, scopes []string) {
	where := strings.Join(scopes, ", ")
	if reason == "notOffered" || reason == "apiDisabled" {
		logging.Debugf("[cloud driver] did not list %s in %s (%s)", typ, where, reason)
		return
	}
	logging.Warnf("[cloud driver] could not list %s in %s (%s); any there are left alone", typ, where, reason)
}

// Delete deletes each listed resource, taking along what its delete cascades to, as cloud-nuke means
// to remove everything it selected, and turning off first the protections the driver can lift when
// lift is set. It sends the uid and creation time the list read, so the driver refuses, as
// expectMismatch, a resource that was replaced by another of the same name since.
func (d *Client) Delete(ctx context.Context, listed []Resource, lift bool) ([]DeleteResult, error) {
	ids := make([]any, len(listed))
	for i, r := range listed {
		ids[i] = r.ID
		if expect := expectOf(r); expect != nil {
			ids[i] = map[string]any{"id": r.ID, "expect": expect}
		}
	}
	var result struct {
		Results []DeleteResult `json:"results"`
	}
	params := map[string]any{"ids": ids, "allowCascade": true}
	if lift {
		params["liftProtections"] = true
	}
	err := d.call(ctx, "delete", params, &result)
	return result.Results, err
}

// GetError is why the driver could not read one ID a get asked for.
type GetError struct {
	ID    string `json:"id"`
	Error *Error `json:"error"`
}

// Get reads the resources with the driver IDs ids, at most 100, with each one's properties when
// includeProperties is set. It returns those it read, and why it could not read the others.
func (d *Client) Get(ctx context.Context, ids []string, includeProperties bool) ([]Resource, []GetError, error) {
	var result struct {
		Resources []Resource `json:"resources"`
		Errors    []GetError `json:"errors"`
	}
	params := map[string]any{"ids": ids}
	if includeProperties {
		params["includeProperties"] = true
	}
	err := d.call(ctx, "get", params, &result)
	return result.Resources, result.Errors, err
}

// Update sets properties of the resource with the driver ID id, as a JSON merge patch of its
// top-level properties.
func (d *Client) Update(ctx context.Context, r Resource, patch map[string]any) error {
	params := map[string]any{"id": r.ID, "patch": patch}
	if expect := expectOf(r); expect != nil {
		params["expect"] = expect
	}
	return d.call(ctx, "update", params, nil)
}

// expectOf is what the driver checks a change of r against, so it changes no resource that took r's
// place since the list: the uid and creation time the list read, or nil when it read neither, since
// the driver refuses an empty expect.
func expectOf(r Resource) map[string]any {
	expect := map[string]any{}
	if r.UID != "" {
		expect["uid"] = r.UID
	}
	if r.CreatedAt != nil {
		expect["createdAt"] = r.CreatedAt.UTC().Format(time.RFC3339)
	}
	if len(expect) == 0 {
		return nil
	}
	return expect
}

// unreadStatus says whether a list's scope status means the scope was not read: unknown, or a status
// this client does not know, which the protocol says to read as unknown.
func unreadStatus(status string) bool { return status != "ok" && status != "disabled" }

// ListEveryScope lists typ as List does, but returns how the list went in every scope, ok and disabled
// ones among them, and logs nothing about them, for a caller that judges each scope against what its
// run asks for.
func (d *Client) ListEveryScope(ctx context.Context, typ string, scopes any, includeProperties bool) ([]Resource, []Scope, error) {
	var result struct {
		Scopes []Scope `json:"scopes"`
	}
	params := map[string]any{"type": typ, "scopes": scopes}
	if includeProperties {
		params["includeProperties"] = true
	}
	id, err := d.request(ctx, "list", params, &result)
	d.mu.Lock()
	found := d.items[id]
	delete(d.items, id)
	d.mu.Unlock()
	if err != nil {
		return nil, nil, err
	}
	return found, result.Scopes, nil
}

// Unread reports whether sc is a scope the list could not finish, which may hold resources it did
// not send.
func (sc Scope) Unread() bool { return unreadStatus(sc.Status) }
