// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package gnmitest

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net"
	"slices"
	"sync"

	gpb "github.com/openconfig/gnmi/proto/gnmi"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/peer"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"k8s.io/utils/clock"
)

// Config describes a fake target. Only Certificate is required.
type Config struct {
	// Certificate is the server certificate the target presents. A test can
	// issue one for a server name the client does not expect.
	Certificate tls.Certificate
	// ClientCAs, when set, makes the target require a client certificate
	// that verifies against this pool.
	ClientCAs *x509.CertPool
	// ListenAddress is the host:port the target listens on. Default:
	// 127.0.0.1:0, which only the test's own process reaches. A target that
	// runs in a pod sets an address the pod's network serves, such as :9339.
	ListenAddress string
	// Username, when set, makes the target refuse with Unauthenticated any
	// call whose metadata does not carry it and Password.
	Username string
	// Password is the password that goes with Username.
	Password string

	// Models are the models Capabilities reports.
	Models []*gpb.ModelData
	// Encodings are the encodings Capabilities reports and Get and Subscribe
	// accept. Only JSON and JSON_IETF are supported. Default: both. A request
	// that leaves its encoding unset asks for JSON, so with JSON_IETF alone it
	// is refused.
	Encodings []gpb.Encoding
	// GNMIVersion is the gNMI version Capabilities reports. Default: 0.10.0.
	GNMIVersion string

	// ListKeys names the key leaves of each list, by list name, so that a
	// subscription can report each entry's leaves under a keyed path. A list
	// not named here is keyed by "name" when every entry has one; any other
	// list is reported as one leaf holding the whole array.
	ListKeys map[string][]string

	// Chassis is the name of the chassis component. Default: chassis.
	Chassis string
	// Model is served at the chassis component's state/model-name when set.
	Model string
	// Serial is served at the chassis component's state/serial-no when set.
	Serial string
	// SoftwareVersion is served at /system/state/software-version when set.
	SoftwareVersion string

	// InitialConfig is the JSON config tree the target starts with. Default:
	// an empty object.
	InitialConfig []byte

	// CommitConfirmed enables the gNMI commit-confirmed extension. Without
	// it, a Set carrying the extension fails with Unimplemented.
	CommitConfirmed bool
	// Clock drives commit-confirmed rollback and timestamps. Default: the
	// real clock. Tests pass a k8s.io/utils/clock/testing.FakeClock.
	Clock clock.WithDelayedExecution
}

// Target is a running fake gNMI target.
type Target struct {
	cfg Config
	lis *trackingListener
	srv *grpc.Server

	mu         sync.Mutex
	tree       map[string]any
	serial     string
	state      map[string]string
	sets       []*gpb.SetRequest
	gets       []*gpb.GetRequest
	refuseLast bool
	failSets   codes.Code
	drop       dropFault
	held       chan struct{}
	stalled    bool
	stalledAt  [][]*gpb.PathElem
	subs       map[*subscriber]struct{}
	pending    *pendingCommit
	commitGen  uint64
}

type dropFault int

const (
	dropNone dropFault = iota
	dropBefore
	dropAfter
)

// Start starts a target on a TLS listener, on 127.0.0.1 unless
// Config.ListenAddress says otherwise.
func Start(cfg Config) (*Target, error) {
	if len(cfg.Certificate.Certificate) == 0 {
		return nil, errors.New("gnmitest: Config.Certificate is required")
	}
	if len(cfg.Encodings) == 0 {
		cfg.Encodings = []gpb.Encoding{gpb.Encoding_JSON_IETF, gpb.Encoding_JSON}
	}
	for _, e := range cfg.Encodings {
		if e != gpb.Encoding_JSON && e != gpb.Encoding_JSON_IETF {
			return nil, fmt.Errorf("gnmitest: encoding %s is not supported", e)
		}
	}
	if cfg.GNMIVersion == "" {
		cfg.GNMIVersion = "0.10.0"
	}
	if cfg.Chassis == "" {
		cfg.Chassis = "chassis"
	}
	if cfg.Clock == nil {
		cfg.Clock = clock.RealClock{}
	}
	tree := map[string]any{}
	if len(cfg.InitialConfig) > 0 {
		v, err := decodeJSON(cfg.InitialConfig)
		if err != nil {
			return nil, fmt.Errorf("gnmitest: InitialConfig: %w", err)
		}
		m, ok := v.(map[string]any)
		if !ok {
			return nil, errors.New("gnmitest: InitialConfig must be a JSON object")
		}
		tree = m
	}

	tlsCfg := &tls.Config{
		Certificates: []tls.Certificate{cfg.Certificate},
		MinVersion:   tls.VersionTLS12,
	}
	if cfg.ClientCAs != nil {
		tlsCfg.ClientCAs = cfg.ClientCAs
		tlsCfg.ClientAuth = tls.RequireAndVerifyClientCert
	}
	if cfg.ListenAddress == "" {
		cfg.ListenAddress = "127.0.0.1:0"
	}
	l, err := net.Listen("tcp", cfg.ListenAddress)
	if err != nil {
		return nil, fmt.Errorf("gnmitest: listen: %w", err)
	}
	t := &Target{
		cfg:  cfg,
		lis:  &trackingListener{Listener: l, conns: map[string]net.Conn{}},
		tree: tree,
		subs: map[*subscriber]struct{}{},
	}
	t.srv = grpc.NewServer(
		grpc.Creds(credentials.NewTLS(tlsCfg)),
		grpc.UnaryInterceptor(func(ctx context.Context, req any, _ *grpc.UnaryServerInfo, next grpc.UnaryHandler) (any, error) {
			if err := t.authenticate(ctx); err != nil {
				return nil, err
			}
			return next(ctx, req)
		}),
		grpc.StreamInterceptor(func(srv any, stream grpc.ServerStream, _ *grpc.StreamServerInfo, next grpc.StreamHandler) error {
			if err := t.authenticate(stream.Context()); err != nil {
				return err
			}
			return next(srv, stream)
		}),
	)
	gpb.RegisterGNMIServer(t.srv, &server{t: t})
	go func() { _ = t.srv.Serve(t.lis) }()
	return t, nil
}

// Addr returns the host:port the target listens on.
func (t *Target) Addr() string { return t.lis.Addr().String() }

// Close stops the target, closing every connection and stream.
func (t *Target) Close() {
	t.mu.Lock()
	if t.pending != nil {
		t.pending.timer.Stop()
		t.pending = nil
	}
	t.mu.Unlock()
	t.srv.Stop()
}

// Tree returns a copy of the config tree. It holds config only: the identity
// leaves are added to what Get and Subscribe read, not stored in the tree.
func (t *Target) Tree() map[string]any {
	t.mu.Lock()
	defer t.mu.Unlock()
	return deepCopy(t.tree).(map[string]any)
}

// TreeJSON returns the config tree as JSON with sorted keys.
func (t *Target) TreeJSON() []byte {
	b, err := json.Marshal(t.Tree())
	if err != nil {
		// The tree holds only values decoded from JSON.
		panic(err)
	}
	return b
}

// SetRequests returns a copy of every SetRequest the target received, in
// order, including those it refused or dropped.
func (t *Target) SetRequests() []*gpb.SetRequest {
	t.mu.Lock()
	defer t.mu.Unlock()
	out := make([]*gpb.SetRequest, len(t.sets))
	for i, r := range t.sets {
		out[i] = proto.Clone(r).(*gpb.SetRequest)
	}
	return out
}

// GetRequests returns a copy of every GetRequest the target received, in
// order, including those it refused.
func (t *Target) GetRequests() []*gpb.GetRequest {
	t.mu.Lock()
	defer t.mu.Unlock()
	out := make([]*gpb.GetRequest, len(t.gets))
	for i, r := range t.gets {
		out[i] = proto.Clone(r).(*gpb.GetRequest)
	}
	return out
}

// Connections returns how many client connections are open.
func (t *Target) Connections() int {
	t.lis.mu.Lock()
	defer t.lis.mu.Unlock()
	return len(t.lis.conns)
}

// Subscriptions counts the open Subscribe calls that the target accepted, a
// stalled one included.
func (t *Target) Subscriptions() int {
	t.mu.Lock()
	defer t.mu.Unlock()
	return len(t.subs)
}

// DropConnections closes every open client connection. The target goes on
// accepting new ones.
func (t *Target) DropConnections() {
	t.lis.mu.Lock()
	conns := slices.Collect(maps.Values(t.lis.conns))
	t.lis.mu.Unlock()
	for _, c := range conns {
		_ = c.Close()
	}
}

// authenticate checks the username and password in a call's metadata.
func (t *Target) authenticate(ctx context.Context) error {
	if t.cfg.Username == "" {
		return nil
	}
	md, _ := metadata.FromIncomingContext(ctx)
	if !slices.Equal(md.Get("username"), []string{t.cfg.Username}) || !slices.Equal(md.Get("password"), []string{t.cfg.Password}) {
		return status.Error(codes.Unauthenticated, "wrong username or password")
	}
	return nil
}

// CommitPending reports whether a commit-confirmed commit awaits confirmation.
func (t *Target) CommitPending() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.pending != nil
}

// RefuseLastOperation makes the next Set fail with InvalidArgument on its last
// operation (in gNMI order: deletes, replaces, then updates), leaving the
// tree unchanged.
func (t *Target) RefuseLastOperation() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.refuseLast = true
}

// FailSets makes every Set fail with the code, applying nothing, including
// a commit-confirmed confirm or cancel, until FailSets(codes.OK). The Sets
// are still recorded.
func (t *Target) FailSets(code codes.Code) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.failSets = code
}

// DropBeforeSet makes the target close the connection carrying the next Set
// without applying it.
func (t *Target) DropBeforeSet() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.drop = dropBefore
}

// DropAfterSet makes the target apply the next Set, then close its connection
// before responding, so the change stands while the client sees an error.
func (t *Target) DropAfterSet() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.drop = dropAfter
}

// HoldNextSet makes the target hold the next Set, without applying it, until
// the client gives up on the call or release is called. A released Set is then
// applied as usual. SetRequests records it when it arrives.
func (t *Target) HoldNextSet() (release func()) {
	t.mu.Lock()
	defer t.mu.Unlock()
	held := make(chan struct{})
	t.held = held
	var once sync.Once
	return func() { once.Do(func() { close(held) }) }
}

// StallSubscriptions holds every subscription's responses, including the
// initial updates and sync marker of a new one, until ReleaseSubscriptions.
func (t *Target) StallSubscriptions() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.stalled = true
}

// StallSubscriptionsAt holds the responses of every subscription, new ones
// included, that asks for path or a node under it, until
// ReleaseSubscriptions. Other subscriptions go on as usual.
func (t *Target) StallSubscriptionsAt(path string) {
	elems := MustParsePath(path).GetElem()
	t.mu.Lock()
	defer t.mu.Unlock()
	t.stalledAt = append(t.stalledAt, elems)
}

// stalledLocked reports whether s's responses are held.
func (t *Target) stalledLocked(s *subscriber) bool {
	if t.stalled {
		return true
	}
	for _, at := range t.stalledAt {
		for _, elems := range s.elems {
			if len(elems) >= len(at) && slices.EqualFunc(at, elems[:len(at)], sameElem) {
				return true
			}
		}
	}
	return false
}

// sameElem reports whether two path elements name the same node, with keys
// compared as the target compares them.
func sameElem(a, b *gpb.PathElem) bool {
	if a.GetName() != b.GetName() || len(a.GetKey()) != len(b.GetKey()) {
		return false
	}
	for k, v := range a.GetKey() {
		w, ok := b.GetKey()[k]
		if !ok || !keyEqual(w, v) {
			return false
		}
	}
	return true
}

// ReleaseSubscriptions delivers the responses held since StallSubscriptions
// or StallSubscriptionsAt, in order.
func (t *Target) ReleaseSubscriptions() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.stalled = false
	t.stalledAt = nil
	for s := range t.subs {
		s.signal()
	}
}

// EndSubscriptions ends every open subscription with Unavailable and keeps
// the connections open, so a client sees a subscription end on a live
// session. New subscriptions are served as usual.
func (t *Target) EndSubscriptions() {
	t.mu.Lock()
	defer t.mu.Unlock()
	for s := range t.subs {
		s.ended = true
		s.signal()
	}
}

// ReportSerial makes the target report serial instead of Config.Serial. An
// empty serial restores Config.Serial. Subscribers to the serial see the
// change.
func (t *Target) ReportSerial(serial string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.changeLocked(func() { t.serial = serial })
}

// ReportState makes the target report value, a string, at the leaf at path,
// on top of its config tree, as an element reports operational state that a
// Set does not replace. A Set, ChangeOutOfBand and a commit-confirmed
// rollback leave the leaf as it is. An empty value stops the report.
// Subscribers see the change.
func (t *Target) ReportState(path, value string) {
	MustParsePath(path)
	t.mu.Lock()
	defer t.mu.Unlock()
	t.changeLocked(func() {
		if t.state == nil {
			t.state = map[string]string{}
		}
		if value == "" {
			delete(t.state, path)
		} else {
			t.state[path] = value
		}
	})
}

// ChangeOutOfBand applies req's operations as a change made on the element by
// something other than a gNMI client: it is not recorded in SetRequests,
// ignores faults and pending commits, and is applied all or nothing.
// Subscribers see the change. A commit-confirmed rollback restores the config
// as it was before the commit, discarding any config change made here
// meanwhile, and keeps the state as it is.
func (t *Target) ChangeOutOfBand(req *gpb.SetRequest) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	next, _, err := applyOps(t.tree, req, false)
	if err != nil {
		return err
	}
	t.changeLocked(func() { t.tree = next })
	return nil
}

// DeleteSubtreeOutOfBand deletes the node at path, as ChangeOutOfBand does,
// but reports it to each subscription that loses leaves under it as one
// delete of path, not a delete per leaf, as a target may for a removed list
// entry or container. path must not be above any subscription's prefix.
func (t *Target) DeleteSubtreeOutOfBand(path *gpb.Path) error {
	elems, err := join(nil, path)
	if err != nil {
		return err
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	next, _, err := applyOps(t.tree, &gpb.SetRequest{Delete: []*gpb.Path{path}}, false)
	if err != nil {
		return err
	}
	t.changeAtLocked(func() { t.tree = next }, elems)
	return nil
}

// changeLocked runs fn, which changes what reads return, and queues the
// difference for every subscriber.
func (t *Target) changeLocked(fn func()) { t.changeAtLocked(fn, nil) }

// changeAtLocked is changeLocked, reporting the leaves removed under at as
// one delete of at.
func (t *Target) changeAtLocked(fn func(), at []*gpb.PathElem) {
	before := t.viewLocked()
	fn()
	after := t.viewLocked()
	ts := t.cfg.Clock.Now().UnixNano()
	for s := range t.subs {
		s.diff(before, after, ts, at)
	}
}

// viewLocked returns what Get and Subscribe read: a copy of the config tree
// with the identity leaves added.
func (t *Target) viewLocked() map[string]any {
	v := deepCopy(t.tree).(map[string]any)
	chassis := "/components/component[name=" + escapeKey(t.cfg.Chassis) + "]/state/"
	serial := t.cfg.Serial
	if t.serial != "" {
		serial = t.serial
	}
	v = overlay(v, chassis+"serial-no", serial)
	v = overlay(v, chassis+"model-name", t.cfg.Model)
	v = overlay(v, "/system/state/software-version", t.cfg.SoftwareVersion)
	for _, path := range slices.Sorted(maps.Keys(t.state)) {
		v = overlay(v, path, t.state[path])
	}
	return v
}

// overlay sets the leaf at path to value when value is set. A config tree
// whose shape blocks the path is left as it is.
func overlay(root map[string]any, path, value string) map[string]any {
	if value == "" {
		return root
	}
	if next, err := replaceAt(root, MustParsePath(path).GetElem(), value); err == nil {
		return next
	}
	return root
}

func escapeKey(s string) string {
	var b []byte
	for i := 0; i < len(s); i++ {
		if s[i] == ']' || s[i] == '\\' {
			b = append(b, '\\')
		}
		b = append(b, s[i])
	}
	return string(b)
}

// dropConn closes the connection that carried ctx's request.
func (t *Target) dropConn(ctx context.Context) {
	p, ok := peer.FromContext(ctx)
	if !ok {
		return
	}
	t.lis.closeConn(p.Addr.String())
}

// trackingListener remembers accepted connections by remote address, so the
// target can close the one carrying a given request.
type trackingListener struct {
	net.Listener
	mu    sync.Mutex
	conns map[string]net.Conn
}

func (l *trackingListener) Accept() (net.Conn, error) {
	c, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	tc := &trackedConn{Conn: c, l: l}
	l.mu.Lock()
	l.conns[c.RemoteAddr().String()] = tc
	l.mu.Unlock()
	return tc, nil
}

func (l *trackingListener) closeConn(addr string) {
	l.mu.Lock()
	c := l.conns[addr]
	l.mu.Unlock()
	if c != nil {
		_ = c.Close()
	}
}

type trackedConn struct {
	net.Conn
	l *trackingListener
}

func (c *trackedConn) Close() error {
	c.l.mu.Lock()
	if c.l.conns[c.RemoteAddr().String()] == c {
		delete(c.l.conns, c.RemoteAddr().String())
	}
	c.l.mu.Unlock()
	return c.Conn.Close()
}

// server implements the gNMI service for a Target.
type server struct {
	gpb.UnimplementedGNMIServer
	t *Target
}

func (s *server) Capabilities(context.Context, *gpb.CapabilityRequest) (*gpb.CapabilityResponse, error) {
	resp := &gpb.CapabilityResponse{
		SupportedEncodings: append([]gpb.Encoding(nil), s.t.cfg.Encodings...),
		GNMIVersion:        s.t.cfg.GNMIVersion,
	}
	for _, m := range s.t.cfg.Models {
		resp.SupportedModels = append(resp.SupportedModels, proto.Clone(m).(*gpb.ModelData))
	}
	return resp, nil
}

func (s *server) Get(_ context.Context, req *gpb.GetRequest) (*gpb.GetResponse, error) {
	t := s.t
	t.mu.Lock()
	t.gets = append(t.gets, proto.Clone(req).(*gpb.GetRequest))
	t.mu.Unlock()
	if err := t.checkEncoding(req.GetEncoding()); err != nil {
		return nil, err
	}
	t.mu.Lock()
	view := t.viewLocked()
	t.mu.Unlock()
	ts := t.cfg.Clock.Now().UnixNano()
	resp := &gpb.GetResponse{}
	for _, p := range req.GetPath() {
		elems, err := join(req.GetPrefix(), p)
		if err != nil {
			return nil, err
		}
		v, ok := lookup(view, elems)
		if !ok {
			return nil, status.Errorf(codes.NotFound, "%s does not exist", pathString(elems))
		}
		val, err := encode(v, req.GetEncoding())
		if err != nil {
			return nil, err
		}
		resp.Notification = append(resp.Notification, &gpb.Notification{
			Timestamp: ts,
			Prefix:    req.GetPrefix(),
			Update:    []*gpb.Update{{Path: p, Val: val}},
		})
	}
	return resp, nil
}

func (s *server) Set(ctx context.Context, req *gpb.SetRequest) (*gpb.SetResponse, error) {
	t := s.t
	t.mu.Lock()
	t.sets = append(t.sets, proto.Clone(req).(*gpb.SetRequest))
	drop, refuse := t.drop, t.refuseLast
	t.drop, t.refuseLast = dropNone, false
	if code := t.failSets; code != codes.OK {
		t.mu.Unlock()
		return nil, status.Errorf(code, "gnmitest: Set failed with %s", code)
	}
	if drop == dropBefore {
		t.mu.Unlock()
		t.dropConn(ctx)
		return nil, status.Error(codes.Unavailable, "gnmitest: connection dropped before Set")
	}
	if held := t.held; held != nil {
		t.held = nil
		t.mu.Unlock()
		select {
		case <-held:
		case <-ctx.Done():
			// The client gave up: the Set is not applied.
			return nil, status.FromContextError(ctx.Err()).Err()
		}
		t.mu.Lock()
	}
	results, err := t.setLocked(req, refuse)
	t.mu.Unlock()
	if err != nil {
		return nil, err
	}
	if drop == dropAfter {
		t.dropConn(ctx)
		return nil, status.Error(codes.Unavailable, "gnmitest: connection dropped after Set")
	}
	return &gpb.SetResponse{
		Prefix:    req.GetPrefix(),
		Response:  results,
		Timestamp: t.cfg.Clock.Now().UnixNano(),
	}, nil
}

// setLocked applies a client's SetRequest, honouring the commit-confirmed
// extension.
func (t *Target) setLocked(req *gpb.SetRequest, refuse bool) ([]*gpb.UpdateResult, error) {
	commit, err := commitExtension(req)
	if err != nil {
		return nil, err
	}
	if commit != nil {
		if !t.cfg.CommitConfirmed {
			return nil, status.Error(codes.Unimplemented, "commit-confirmed is not enabled")
		}
		return t.commitLocked(req, commit, refuse)
	}
	if t.pending != nil {
		return nil, status.Error(codes.FailedPrecondition, "a commit is pending: confirm or cancel it first")
	}
	next, results, err := applyOps(t.tree, req, refuse)
	if err != nil {
		return nil, err
	}
	t.changeLocked(func() { t.tree = next })
	return results, nil
}

// applyOps applies req's deletes, replaces and updates, in that order, to a
// copy of tree and returns the copy. On any error tree is untouched.
func applyOps(tree map[string]any, req *gpb.SetRequest, refuseLast bool) (map[string]any, []*gpb.UpdateResult, error) {
	if len(req.GetUnionReplace()) > 0 {
		return nil, nil, status.Error(codes.Unimplemented, "union_replace is not supported")
	}
	type op struct {
		kind gpb.UpdateResult_Operation
		path *gpb.Path
		val  *gpb.TypedValue
	}
	var ops []op
	for _, p := range req.GetDelete() {
		ops = append(ops, op{gpb.UpdateResult_DELETE, p, nil})
	}
	for _, u := range req.GetReplace() {
		ops = append(ops, op{gpb.UpdateResult_REPLACE, u.GetPath(), u.GetVal()})
	}
	for _, u := range req.GetUpdate() {
		ops = append(ops, op{gpb.UpdateResult_UPDATE, u.GetPath(), u.GetVal()})
	}

	next := deepCopy(tree).(map[string]any)
	results := make([]*gpb.UpdateResult, 0, len(ops))
	for i, o := range ops {
		elems, err := join(req.GetPrefix(), o.path)
		if err != nil {
			return nil, nil, err
		}
		if refuseLast && i == len(ops)-1 {
			return nil, nil, status.Errorf(codes.InvalidArgument, "%s %s: refused", o.kind, pathString(elems))
		}
		if o.kind == gpb.UpdateResult_DELETE {
			next = deleteAt(next, elems)
		} else {
			var v any
			if v, err = decodeValue(o.val); err == nil {
				if o.kind == gpb.UpdateResult_REPLACE {
					// A replace writes config: the state under the node stays.
					if old, ok := lookup(next, elems); ok {
						v = carryState(old, v, false)
					}
					next, err = replaceAt(next, elems, v)
				} else {
					next, err = updateAt(next, elems, v)
				}
			}
		}
		if err != nil {
			return nil, nil, status.Errorf(codes.InvalidArgument, "%s %s: %v", o.kind, pathString(elems), err)
		}
		results = append(results, &gpb.UpdateResult{Path: o.path, Op: o.kind})
	}
	return next, results, nil
}

// join returns the elements of prefix followed by those of p, refusing
// wildcards. The deprecated element field is ignored.
func join(prefix, p *gpb.Path) ([]*gpb.PathElem, error) {
	elems := append(append([]*gpb.PathElem(nil), prefix.GetElem()...), p.GetElem()...)
	for _, e := range elems {
		if e.GetName() == "*" || e.GetName() == "..." {
			return nil, status.Errorf(codes.InvalidArgument, "wildcards are not supported: %s", pathString(elems))
		}
		for _, v := range e.GetKey() {
			if v == "*" {
				return nil, status.Errorf(codes.InvalidArgument, "wildcards are not supported: %s", pathString(elems))
			}
		}
	}
	return elems, nil
}

// decodeValue turns a TypedValue into a tree value.
func decodeValue(v *gpb.TypedValue) (any, error) {
	switch x := v.GetValue().(type) {
	case *gpb.TypedValue_JsonIetfVal:
		return decodeJSON(x.JsonIetfVal)
	case *gpb.TypedValue_JsonVal:
		return decodeJSON(x.JsonVal)
	case *gpb.TypedValue_StringVal:
		return x.StringVal, nil
	case *gpb.TypedValue_BoolVal:
		return x.BoolVal, nil
	case *gpb.TypedValue_IntVal:
		return json.Number(fmt.Sprint(x.IntVal)), nil
	case *gpb.TypedValue_UintVal:
		return json.Number(fmt.Sprint(x.UintVal)), nil
	case *gpb.TypedValue_DoubleVal:
		return json.Number(fmt.Sprint(x.DoubleVal)), nil
	case nil:
		return nil, errors.New("no value")
	default:
		return nil, fmt.Errorf("value type %T is not supported", x)
	}
}

// encode returns v as a TypedValue in enc, which checkEncoding accepted.
func encode(v any, enc gpb.Encoding) (*gpb.TypedValue, error) {
	b, err := json.Marshal(v)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "encode: %v", err)
	}
	if enc == gpb.Encoding_JSON_IETF {
		return &gpb.TypedValue{Value: &gpb.TypedValue_JsonIetfVal{JsonIetfVal: b}}, nil
	}
	return &gpb.TypedValue{Value: &gpb.TypedValue_JsonVal{JsonVal: b}}, nil
}

func (t *Target) checkEncoding(enc gpb.Encoding) error {
	for _, e := range t.cfg.Encodings {
		if e == enc {
			return nil
		}
	}
	return status.Errorf(codes.InvalidArgument, "encoding %s is not supported", enc)
}
