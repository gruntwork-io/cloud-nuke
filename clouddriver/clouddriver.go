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
	"maps"
	"os"
	"os/exec"
	"slices"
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
	Scope string `json:"scope"`
	// Kind is what kind of scope it is: global, region or zone.
	Kind   string `json:"kind"`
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
	// cloud is the cloud of the driver that answered it, aws or gcp, which ErrorCode reads.
	cloud string
}

// Error says what failed. A nil *Error, which a driver that breaks the protocol can leave where an
// error belongs, still reads as one, so a run that wraps or checks it does not crash.
func (e *Error) Error() string {
	if e == nil {
		return "the cloud driver gave no reason"
	}
	return e.Kind + ": " + e.Message
}

// ErrorCode is the code cloud-nuke's error checks, such as util.IsWarningError, read from e: the
// cloud's own code, except for a throttle, which reads as AWS's ThrottlingException on any cloud, so
// a throttle still pauses the run. On AWS a dependency reads as DependencyViolation too, since the
// driver may tell one from a message whose code does not say so, and cloud-nuke's own AWS code warns
// of it. On Google Cloud it keeps its own code, and fails, as cloud-nuke's own GCP code does.
func (e *Error) ErrorCode() string {
	switch {
	case e == nil:
		return ""
	case e.Kind == "throttled":
		return "ThrottlingException"
	case e.Kind == "dependencyViolation" && e.cloud == "aws":
		return "DependencyViolation"
	case e.CloudCode != "":
		return e.CloudCode
	}
	return e.Kind
}

// ErrorMessage and ErrorFault complete smithy.APIError, the interface cloud-nuke's error checks read.
func (e *Error) ErrorMessage() string {
	if e == nil {
		return ""
	}
	return e.Message
}
func (e *Error) ErrorFault() smithy.ErrorFault { return smithy.FaultUnknown }

// retried are the kinds of a configure failure that may pass on another try. Open keeps any other,
// such as accessDenied, as the driver's failure for the rest of the run.
var retried = []string{"throttled", "internal", "timedOut", "cancelled", "conflict"}

// lasting says whether a configure failure will fail again: the driver answered it with a kind
// another try does not change. A driver that exited, or a configure that ran out of time, may work
// on another try.
func lasting(err error) bool {
	var e *Error
	return errors.As(err, &e) && !slices.Contains(retried, e.Kind)
}

// Client is one running driver, configured for one target: an AWS account or a Google Cloud project.
// It is safe for concurrent use.
type Client struct {
	in io.WriteCloser
	// writing serializes requests on in. It is never held with mu, so a write that waits for the
	// driver to read its input never stops read from taking the driver's answers.
	writing sync.Mutex

	typesCache

	scopesCache

	// key is the client's entry in open.
	key string
	// cloud is the cloud configure said the driver serves, aws or gcp, and levels are what configure
	// said the session may do.
	cloud  string
	levels []string
	// proc is the driver's process, and exited is closed once it has exited and exit says how. Both are
	// nil for a client with no process.
	proc   *os.Process
	exited chan struct{}
	// killWait is the package's killWait when the client was made, so a later change to it never
	// races with a client still stopping.
	killWait time.Duration

	mu      sync.Mutex
	next    int
	pending map[int]chan response
	items   map[int][]Resource
	// garbled holds, for a list, why a resource it sent could not be read.
	garbled map[int]error
	// typeOf holds the type of each resource a list or get returned, by its driver ID.
	typeOf map[string]string
	// stderr holds the last lines the driver wrote to standard error.
	stderr []string
	exit   *exitedError
	// err is why calls fail: errExiting once the driver's output ended, then how it exited, or
	// errClosed once Close stopped it.
	err error
}

func newClient(in io.WriteCloser) *Client {
	return &Client{in: in, killWait: killWait, pending: map[int]chan response{}, items: map[int][]Resource{}, garbled: map[int]error{}, typeOf: map[string]string{}}
}

type response struct {
	Result json.RawMessage
	Error  *rpcError
}

type rpcError struct {
	Message string `json:"message"`
	Data    *Error `json:"data"`
}

var (
	errExiting = errors.New("the cloud driver exited")
	errClosed  = errors.New("the cloud driver was closed")
)

// exitedError is how the driver exited, with the last it wrote to standard error.
type exitedError struct {
	status  string
	success bool
	stderr  []string
}

func (e *exitedError) Error() string {
	msg := "the cloud driver exited"
	if e.status != "" {
		msg += " (" + e.status + ")"
	}
	if len(e.stderr) > 0 {
		msg += "; the last it wrote to standard error:\n" + strings.Join(e.stderr, "\n")
	}
	return msg
}

// stderrLines is how many of the driver's last lines on standard error an error carries.
const stderrLines = 20

// handshakeTimeout bounds how long Open waits for a driver to answer configure, so one that never
// answers cannot hold Open forever.
var handshakeTimeout = 2 * time.Minute

// stopTimeout bounds how long Close waits for a driver's running calls to finish before it kills the
// driver. A driver whose configure failed changes nothing yet, so Open waits only refusedStopTimeout,
// long enough to read what the driver last wrote.
var (
	stopTimeout        = 30 * time.Second
	refusedStopTimeout = 5 * time.Second
)

// killWait bounds each wait for a driver that should be gone: for its output to end once it has
// exited, which a process it started can hold open, and for it to exit once it is killed.
var killWait = 5 * time.Second

var (
	openMu sync.Mutex
	open   = map[string]*Client{}
	// failed holds why a driver could not start or be configured, so the run's other types and
	// regions get the same error rather than each starting a driver of its own.
	failed = map[string]error{}
	// starting holds, for a driver an Open is starting, a channel closed once it has started or failed,
	// so another Open of it waits for that one rather than start a second.
	starting = map[string]chan struct{}{}
	// allowed are the levels beyond read that each driver the run opens asks for, as Allow sets them.
	allowed []string
)

// Allow lets each driver the run opens from now on do more than read, at the protocol's levels:
// update, to stamp a first-seen tag or clear what keeps a resource from being deleted; delete; and
// lift, to turn off a protection before a delete, which needs delete. A driver's levels are fixed when
// it starts, and one driver serves every use of its target in the run, so a run allows the widest it
// needs before it opens a driver. Each call adds to what the calls before it allowed. With none, a
// driver may only read.
func Allow(levels ...string) {
	openMu.Lock()
	defer openMu.Unlock()
	for _, level := range levels {
		if !slices.Contains(allowed, level) {
			allowed = append(allowed, level)
		}
	}
}

// Open returns the driver at path configured for target, starting it on first use, or again once
// it has exited or was closed. A run shares one process per cloud and target across every region and
// type. A driver that cannot start, or whose configure fails in a way another try does not change,
// such as accessDenied, fails every Open of it for the rest of the run; one that exits, runs out of
// time or answers a kind such as throttled is started again by the next Open. Open holds no lock while
// it waits for a driver, so one that is slow to start or stop holds up no other target.
func Open(ctx context.Context, path, target string) (*Client, error) {
	key := path + "\x00" + target
	for {
		openMu.Lock()
		if err, ok := failed[key]; ok {
			openMu.Unlock()
			return nil, err
		}
		if d, ok := open[key]; ok && d.running() {
			openMu.Unlock()
			return d, nil
		}
		if started, ok := starting[key]; ok {
			openMu.Unlock()
			// Another Open is starting the driver: this one takes what it gets, or tries again if it
			// failed in a way another try may change.
			select {
			case <-started:
				continue
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		started := make(chan struct{})
		starting[key] = started
		levels := append([]string{"read"}, allowed...)
		openMu.Unlock()

		d, lasts, err := dial(ctx, path, target, levels)

		openMu.Lock()
		delete(starting, key)
		switch {
		case err == nil:
			d.key = key
			open[key] = d
		case lasts:
			failed[key] = err
		}
		close(started)
		openMu.Unlock()
		return d, err
	}
}

// dial starts the driver at path and configures it for target at levels. It reports whether a failure
// will last: a driver that cannot start, or whose configure fails in a way another try does not change.
func dial(ctx context.Context, path, target string, levels []string) (*Client, bool, error) {
	d, err := start(path)
	if err != nil {
		return nil, true, err
	}
	params := map[string]any{"protocolVersion": "1", "target": target, "levels": levels, "caller": "cloud-nuke"}
	handshake, cancel := context.WithTimeout(ctx, handshakeTimeout)
	defer cancel()
	var configured struct {
		Cloud  string   `json:"cloud"`
		Levels []string `json:"levels"`
	}
	if err := d.call(handshake, "configure", params, &configured); err != nil {
		d.stop(refusedStopTimeout)
		err = fmt.Errorf("configuring the cloud driver for %s: %w", target, err)
		// What the driver wrote to standard error, or an exit that was not clean, may say why.
		var exited *exitedError
		if !errors.As(err, &exited) {
			d.mu.Lock()
			if exit := d.exit; exit != nil && (!exit.success || len(exit.stderr) > 0) {
				err = fmt.Errorf("%w; %s", err, exit.Error())
			}
			d.mu.Unlock()
		}
		return nil, lasting(err), err
	}
	d.cloud, d.levels = configured.Cloud, configured.Levels
	return d, false, nil
}

// Close stops the driver for every holder of d: it starts no new cloud call, and Close waits for
// those running to finish, for up to stopTimeout, before it kills the driver. A call made after Close
// fails, and the next Open starts a new driver. Close returns how the driver exited if it was running
// and did not exit cleanly; a driver that had already exited told its calls why.
func (d *Client) Close() error {
	openMu.Lock()
	if open[d.key] == d {
		delete(open, d.key)
	}
	openMu.Unlock()
	stopped := d.stop(stopTimeout)
	d.mu.Lock()
	defer d.mu.Unlock()
	switch {
	case !stopped:
	case d.exit == nil:
		return errAbandoned
	case !d.exit.success:
		return d.exit
	default:
		logging.Debugf("[cloud driver] stopped: %s", d.exit.status)
	}
	return nil
}

// errAbandoned is why Close gave up on a driver that did not exit even once killed.
var errAbandoned = errors.New("the cloud driver did not exit once killed, so cloud-nuke stopped waiting for it")

// CloseAll closes every driver Open started, as a run does before it exits.
func CloseAll() error {
	openMu.Lock()
	clients := make([]*Client, 0, len(open))
	for _, d := range open {
		clients = append(clients, d)
	}
	openMu.Unlock()
	var errs []error
	for _, d := range clients {
		if err := d.Close(); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// stop closes the driver's input, which stops it, and waits for it to exit, killing it if it has not
// within wait. It reports whether the driver was running until then.
func (d *Client) stop(wait time.Duration) bool {
	d.mu.Lock()
	running := d.err == nil
	if running {
		d.err = errClosed
	}
	d.mu.Unlock()
	_ = d.in.Close()
	if d.exited == nil {
		return running
	}
	select {
	case <-d.exited:
	case <-time.After(wait):
		d.kill()
	}
	return running
}

// kill kills the driver and every process in its group, then waits for it to exit and its output and
// log to end, each for at most killWait. One that does not by then is given up on: its calls fail, and
// no one waits for it.
func (d *Client) kill() {
	_ = killGroup(d.proc)
	select {
	case <-d.exited:
	case <-time.After(3 * d.killWait):
		d.mu.Lock()
		defer d.mu.Unlock()
		for id, ch := range d.pending {
			delete(d.pending, id)
			close(ch)
		}
	}
}

// running reports whether d's process is still answering.
func (d *Client) running() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.err == nil
}

func start(path string) (*Client, error) {
	// The driver lives for the run, not for the call that happens to start it. It runs in a process
	// group of its own, so a kill reaches what it starts too.
	cmd := exec.CommandContext(context.Background(), path)
	ownGroup(cmd)
	in, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	// Its output goes to pipes cloud-nuke closes itself, rather than ones Wait closes, so Wait can say
	// when the driver exited while its output is still read.
	out, outW, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	stderr, stderrW, err := os.Pipe()
	if err != nil {
		closeAll(out, outW)
		return nil, err
	}
	cmd.Stdout, cmd.Stderr = outW, stderrW
	err = cmd.Start()
	closeAll(outW, stderrW)
	if err != nil {
		closeAll(in, out, stderr)
		return nil, fmt.Errorf("starting the cloud driver %s: %w", path, err)
	}
	d := newClient(in)
	d.proc = cmd.Process
	d.exited = make(chan struct{})
	logged, read := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(logged)
		d.readLog(stderr)
	}()
	go func() {
		defer close(read)
		d.read(out)
	}()
	// The driver exits when its standard input closes, which happens when cloud-nuke exits or Close
	// stops it. Its output is then read to the end, or an answer it wrote just before it exited could
	// be lost. A process it started may hold the output open past it, so after killWait its group is
	// killed and the pipes closed. A call still waiting then fails with how the driver exited and the
	// last it wrote to standard error.
	go func() {
		_ = cmd.Wait()
		select {
		case <-read:
		case <-time.After(d.killWait):
			// No process can take the group's ID while one in the group lives.
			_ = killGroup(cmd.Process)
			closeAll(out, stderr)
			<-read
		}
		select {
		case <-logged:
		case <-time.After(d.killWait):
			_ = killGroup(cmd.Process)
			closeAll(stderr)
			<-logged
		}
		closeAll(out, stderr)
		d.mu.Lock()
		defer d.mu.Unlock()
		d.exit = &exitedError{stderr: slices.Clone(d.stderr)}
		if state := cmd.ProcessState; state != nil {
			d.exit.status, d.exit.success = state.String(), state.Success()
		}
		if !errors.Is(d.err, errClosed) {
			d.err = d.exit
		}
		close(d.exited)
		for id, ch := range d.pending {
			delete(d.pending, id)
			close(ch)
		}
	}()
	return d, nil
}

// closeAll closes each of files, ignoring errors.
func closeAll(files ...io.Closer) {
	for _, f := range files {
		_ = f.Close()
	}
}

// readLog keeps the last lines the driver writes to standard error, for the error a call gets if the
// driver exits. Its own log is cloud-nuke's debug output, except what it logs as a warning or an
// error, which a person is told.
func (d *Client) readLog(stderr io.Reader) {
	s := bufio.NewScanner(stderr)
	for s.Scan() {
		line := s.Text()
		d.mu.Lock()
		d.stderr = append(d.stderr, line)
		if len(d.stderr) > stderrLines {
			d.stderr = slices.Clone(d.stderr[len(d.stderr)-stderrLines:])
		}
		d.mu.Unlock()
		if warns(line) {
			logging.Warnf("[cloud driver] %s", line)
		} else {
			logging.Debugf("[cloud driver] %s", line)
		}
	}
	// A line too long to scan ends the log, but the rest is still read, or the driver would block on
	// its next write.
	_, _ = io.Copy(io.Discard, stderr)
}

// warns says whether a line of the driver's log is a warning or an error. The protocol leaves the log
// to the driver, as text for a person; the drivers write one record a line, with a field such as
// level=WARN.
func warns(line string) bool {
	for _, field := range strings.Fields(line) {
		if field == "level=WARN" || field == "level=ERROR" {
			return true
		}
	}
	return false
}

// read hands each answer to the call waiting for it, and keeps each list.item for its list.
func (d *Client) read(out io.Reader) {
	s := bufio.NewScanner(out)
	s.Buffer(make([]byte, 1<<20), 64<<20)
	for s.Scan() {
		d.take(s.Bytes())
	}
	d.mu.Lock()
	if d.err == nil {
		d.err = errExiting
	}
	d.mu.Unlock()
	// If reading stopped at a line too long to scan, the driver is stopped and the rest of its output
	// is still read, so it never blocks on a write and Wait can return.
	_ = d.in.Close()
	_, _ = io.Copy(io.Discard, out)
}

// take handles one line of the driver's output.
func (d *Client) take(line []byte) {
	var m struct {
		ID     *int            `json:"id"`
		Method string          `json:"method"`
		Params json.RawMessage `json:"params"`
		Result json.RawMessage `json:"result"`
		Error  json.RawMessage `json:"error"`
	}
	if err := json.Unmarshal(line, &m); err != nil {
		// It cannot be matched to a call. A list.item is still caught, by its list's count.
		logging.Warnf("[cloud driver] ignoring a line of its output that cannot be read: %v", err)
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	switch {
	case m.ID != nil:
		ch, ok := d.pending[*m.ID]
		if !ok {
			return
		}
		delete(d.pending, *m.ID)
		r := response{Result: m.Result}
		if len(m.Error) > 0 && string(m.Error) != "null" {
			r.Error = &rpcError{}
			if err := json.Unmarshal(m.Error, r.Error); err != nil {
				r.Error = &rpcError{Message: "the cloud driver answered with an error that cannot be read: " + err.Error()}
			}
		}
		ch <- r
	case m.Method == "list.item":
		var item struct {
			RequestID int `json:"requestId"`
		}
		if json.Unmarshal(m.Params, &item) != nil {
			// Its list's count catches it.
			return
		}
		// An item for a request no longer waiting, as one its caller gave up on, is dropped.
		if _, waiting := d.pending[item.RequestID]; !waiting {
			return
		}
		var found struct {
			Resource Resource `json:"resource"`
		}
		if err := json.Unmarshal(m.Params, &found); err != nil {
			if d.garbled[item.RequestID] == nil {
				d.garbled[item.RequestID] = err
			}
			return
		}
		d.items[item.RequestID] = append(d.items[item.RequestID], found.Resource)
	}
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
		return 0, d.failure(ctx)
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
		if ctx.Err() == nil && !d.running() {
			return id, d.failure(ctx)
		}
		return id, err
	}
	select {
	case <-ctx.Done():
		d.forget(id)
		return id, ctx.Err()
	case r, ok := <-ch:
		if !ok {
			return id, d.failure(ctx)
		}
		if r.Error != nil {
			if r.Error.Data != nil && r.Error.Data.Kind != "" {
				return id, &Error{Kind: r.Error.Data.Kind, Message: r.Error.Message, CloudCode: r.Error.Data.CloudCode, cloud: d.cloud}
			}
			return id, errors.New(r.Error.Message)
		}
		if out != nil {
			return id, json.Unmarshal(r.Result, out)
		}
		return id, nil
	}
}

// failure is why d no longer answers. Once its output has ended, it waits for the driver to exit, so
// the error says how it exited and what it last wrote to standard error.
func (d *Client) failure(ctx context.Context) error {
	d.mu.Lock()
	err := d.err
	d.mu.Unlock()
	if !errors.Is(err, errExiting) || d.exited == nil {
		return err
	}
	select {
	case <-d.exited:
	case <-ctx.Done():
		return err
	case <-time.After(d.killWait):
		// It closed its output but has not exited.
		return err
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.err
}

// forget drops a request its caller no longer waits for, with any list items it holds.
func (d *Client) forget(id int) {
	d.mu.Lock()
	defer d.mu.Unlock()
	delete(d.pending, id)
	delete(d.items, id)
	delete(d.garbled, id)
}

// own marks errors as the driver's, so they read as its cloud's errors.
func (d *Client) own(errs ...*Error) {
	for _, e := range errs {
		if e != nil {
			e.cloud = d.cloud
		}
	}
}

// TypeOf is the type of the resource with the driver ID id, as a list or a get through d returned it,
// such as AWS::EC2::VPC. The protocol keeps IDs opaque, so a caller reads a type here rather than from
// an ID. It is false for an ID no list or get returned, such as one only a reference names.
func (d *Client) TypeOf(id string) (string, bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	typ, ok := d.typeOf[id]
	return typ, ok
}

// List lists typ in scopes, such as region names, or "all", with each resource's properties when
// includeProperties is set. It returns every resource read, and the scopes the driver could not read, which
// hold resources the run cannot see. It logs the scopes the driver could not list typ in.
func (d *Client) List(ctx context.Context, typ string, scopes any, includeProperties bool) ([]Resource, []Scope, error) {
	found, every, err := d.list(ctx, typ, scopes, includeProperties)
	if err != nil {
		return nil, nil, err
	}
	var unread []Scope
	disabled := map[string][]string{}
	for _, sc := range every {
		switch {
		case sc.Unread():
			unread = append(unread, sc)
		case sc.Status == "disabled":
			disabled[sc.Reason] = append(disabled[sc.Reason], sc.Scope)
		}
	}
	for _, reason := range slices.Sorted(maps.Keys(disabled)) {
		logDisabled(typ, reason, disabled[reason])
	}
	return found, unread, nil
}

// ListEveryScope lists typ as List does, but returns how the list went in every scope, ok and disabled
// ones among them, and logs nothing about them, for a caller that judges each scope against what its
// run asks for.
func (d *Client) ListEveryScope(ctx context.Context, typ string, scopes any, includeProperties bool) ([]Resource, []Scope, error) {
	return d.list(ctx, typ, scopes, includeProperties)
}

// list sends a list of typ in scopes and returns every resource it read and how it went in each scope.
// A list that lost a resource on the way could look complete, so it fails whole: when a resource it
// sent cannot be read, or when what arrived differs from the count the driver answers. Every error in
// what it returns reads as its cloud's, and each scope the driver did not read says why.
func (d *Client) list(ctx context.Context, typ string, scopes any, includeProperties bool) ([]Resource, []Scope, error) {
	var result struct {
		Count  *int    `json:"count"`
		Scopes []Scope `json:"scopes"`
	}
	params := map[string]any{"type": typ, "scopes": scopes}
	if includeProperties {
		params["includeProperties"] = true
	}
	id, err := d.request(ctx, "list", params, &result)
	d.mu.Lock()
	found, garbled := d.items[id], d.garbled[id]
	delete(d.items, id)
	delete(d.garbled, id)
	d.mu.Unlock()
	switch {
	case err != nil:
		return nil, nil, err
	case garbled != nil:
		return nil, nil, fmt.Errorf("the cloud driver listed a resource of %s that cannot be read: %w", typ, garbled)
	case result.Count == nil:
		return nil, nil, fmt.Errorf("the cloud driver's list of %s did not say how many resources it sent", typ)
	case *result.Count != len(found):
		return nil, nil, fmt.Errorf("the cloud driver's list of %s said it sent %d resources, but %d arrived", typ, *result.Count, len(found))
	}
	d.mu.Lock()
	for _, r := range found {
		d.typeOf[r.ID] = r.Type
	}
	d.mu.Unlock()
	for _, r := range found {
		d.own(r.ReadError)
	}
	for i := range result.Scopes {
		sc := &result.Scopes[i]
		// The protocol has an unknown scope say why, but a status added later need not.
		if sc.Unread() && sc.Error == nil {
			sc.Error = &Error{Kind: "internal", Message: fmt.Sprintf("the cloud driver did not read %s in %s: it answered %s, with no reason", typ, sc.Scope, sc.Status)}
		}
		d.own(sc.Error)
	}
	return found, result.Scopes, nil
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

// Delete deletes each listed resource in one call, taking along what its delete cascades to, as
// cloud-nuke means to remove everything it selected, and as o says: turning off first the protections
// the driver can lift, and for how long the call may run. It sends the uid and creation time the list
// read, so the driver refuses, as expectMismatch, a resource that was replaced by another of the same
// name since.
func (d *Client) Delete(ctx context.Context, listed []Resource, o DeleteOptions) ([]DeleteResult, error) {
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
	if o.Lift {
		params["liftProtections"] = true
	}
	if seconds := o.timeoutSeconds(); seconds > 0 {
		params["timeoutSeconds"] = seconds
	}
	err := d.call(ctx, "delete", params, &result)
	for _, r := range result.Results {
		d.own(r.Error)
	}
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
	d.mu.Lock()
	for _, r := range result.Resources {
		d.typeOf[r.ID] = r.Type
		d.own(r.ReadError)
	}
	d.mu.Unlock()
	for _, e := range result.Errors {
		d.own(e.Error)
	}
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

// scopesCache holds a client's answer to scopes, once the driver gave one.
type scopesCache struct {
	scopesMu sync.Mutex
	scopes   []Scope
}

// Scopes are the target's scopes, as the driver lists them: global, then on AWS every region, and on
// Google Cloud every region and zone Compute Engine lists, which are none with the Compute Engine API
// off. The driver reads them once a session, so a client asks only until it has an answer.
func (d *Client) Scopes(ctx context.Context) ([]Scope, error) {
	d.scopesMu.Lock()
	defer d.scopesMu.Unlock()
	if d.scopes != nil {
		return d.scopes, nil
	}
	var result struct {
		Scopes []Scope `json:"scopes"`
	}
	if err := d.call(ctx, "scopes", map[string]any{}, &result); err != nil {
		return nil, fmt.Errorf("asking the cloud driver for the target's scopes: %w", err)
	}
	for _, sc := range result.Scopes {
		d.own(sc.Error)
	}
	d.scopes = result.Scopes
	return d.scopes, nil
}

// Unread reports whether sc is a scope the list could not finish, which may hold resources it did
// not send.
func (sc Scope) Unread() bool { return unreadStatus(sc.Status) }
