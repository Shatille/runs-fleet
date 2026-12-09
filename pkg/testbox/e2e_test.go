package testbox

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/Shavakan/runs-fleet/internal/testboxguest"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/ssm"
	"github.com/golang-jwt/jwt/v5"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const testAudience = "https://fleet.example/mcp"

type testIssuer struct {
	key    *rsa.PrivateKey
	server *httptest.Server
}

func newIssuer(t *testing.T) *testIssuer {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	i := &testIssuer{key: key}
	mux := http.NewServeMux()
	mux.HandleFunc("/.well-known/openid-configuration", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"issuer": i.server.URL, "jwks_uri": i.server.URL + "/keys", "id_token_signing_alg_values_supported": []string{"RS256"}})
	})
	mux.HandleFunc("/keys", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"keys": []map[string]string{{"kty": "RSA", "alg": "RS256", "kid": "key", "n": base64.RawURLEncoding.EncodeToString(key.N.Bytes()), "e": base64.RawURLEncoding.EncodeToString(big.NewInt(int64(key.E)).Bytes())}}})
	})
	i.server = httptest.NewServer(mux)
	t.Cleanup(i.server.Close)
	return i
}

func (i *testIssuer) token(t *testing.T, sub, aud string, exp time.Time) string {
	t.Helper()
	token := jwt.NewWithClaims(jwt.SigningMethodRS256, jwt.MapClaims{"sub": sub, "iss": i.server.URL, "aud": aud, "exp": exp.Unix(), "scope": "testbox", "testbox_repositories": []string{"org/repo"}})
	token.Header["typ"] = "at+jwt"
	token.Header["kid"] = "key"
	s, err := token.SignedString(i.key)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

type testInstance struct {
	dir        string
	cancel     context.CancelFunc
	done       chan struct{}
	terminated bool
	num        int64
}

type fixtureFleet struct {
	mu                sync.Mutex
	root, bin, source string
	instances         map[string]*testInstance
}

func (f *fixtureFleet) Dispatch(_ context.Context, b Box) (int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.instances[b.ID] != nil {
		return 0, errors.New("duplicate launch")
	}
	i := &testInstance{dir: filepath.Join(f.root, b.ID[:8]), done: make(chan struct{}), num: int64(len(f.instances) + 1)}
	if err := os.Mkdir(i.dir, 0700); err != nil {
		return 0, err
	}
	checkout := filepath.Join(i.dir, "repo")
	if out, err := exec.Command("git", "clone", "-q", f.source, checkout).CombinedOutput(); err != nil {
		return 0, fmt.Errorf("clone: %s: %w", out, err)
	}
	if err := os.WriteFile(filepath.Join(checkout, "setup-complete"), []byte("ok"), 0600); err != nil {
		return 0, err
	}
	ctx, cancel := context.WithCancel(context.Background())
	i.cancel = cancel
	cmd := exec.CommandContext(ctx, f.bin, "serve", b.ID)
	cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
	cmd.Dir = checkout
	cmd.Env = append(os.Environ(), "TMPDIR="+i.dir)
	if err := cmd.Start(); err != nil {
		cancel()
		return 0, err
	}
	f.instances[b.ID] = i
	go func() { _ = cmd.Wait(); close(i.done) }()
	return i.num, nil
}

func (f *fixtureFleet) Observe(_ context.Context, b Box) (Observation, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	i := f.instances[b.ID]
	if i == nil {
		return Observation{}, nil
	}
	_, err := os.Stat(testboxguest.Socket(b.ID))
	return Observation{RunID: i.num, Instance: fmt.Sprintf("i-%d", i.num), Ready: err == nil}, nil
}

func (f *fixtureFleet) Close(_ context.Context, b Box) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	i := f.instances[b.ID]
	if i == nil {
		return true, nil
	}
	i.cancel()
	<-i.done
	i.terminated = true
	return true, nil
}

type mockSystems struct {
	mu           sync.Mutex
	files        map[string][]byte
	status       map[string]string
	failedUpload bool
	group        sync.WaitGroup
	fleet        *fixtureFleet
}

func (m *mockSystems) objects(w http.ResponseWriter, r *http.Request) {
	m.mu.Lock()
	defer m.mu.Unlock()
	key := r.URL.Path
	if v := r.URL.Query().Get("X-Amz-Expires"); v != "" && v != "900" {
		http.Error(w, "invalid transfer lifetime", http.StatusForbidden)
		return
	}
	switch r.Method {
	case "GET":
		data, ok := m.files[key]
		if !ok {
			w.Header().Set("Content-Type", "application/xml")
			w.WriteHeader(404)
			_, _ = io.WriteString(w, "<Error><Code>NoSuchKey</Code></Error>")
			return
		}
		_, _ = w.Write(data)
	case "PUT":
		if strings.HasSuffix(key, "/passes/result") && !m.failedUpload {
			m.failedUpload = true
			http.Error(w, "expired upload", http.StatusForbidden)
			return
		}
		if r.Header.Get("If-None-Match") == "*" && m.files[key] != nil {
			w.WriteHeader(412)
			_, _ = io.WriteString(w, "<Error><Code>PreconditionFailed</Code></Error>")
			return
		}
		data, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, "read failed", 500)
			return
		}
		m.files[key] = data
	default:
		http.NotFound(w, r)
	}
}

func (m *mockSystems) commands(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/x-amz-json-1.1")
	if strings.HasSuffix(r.Header.Get("X-Amz-Target"), ".GetCommandInvocation") {
		var p struct{ CommandID string }
		_ = json.NewDecoder(r.Body).Decode(&p)
		m.mu.Lock()
		s := m.status[p.CommandID]
		m.mu.Unlock()
		code := 0
		if s == "UploadFailed" {
			s = "Failed"
			code = testboxguest.RetryUpload
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"Status": s, "ResponseCode": code})
		return
	}
	var input ssm.SendCommandInput
	if json.NewDecoder(r.Body).Decode(&input) != nil || len(input.InstanceIds) != 1 || aws.ToString(input.DocumentName) != "testbox" {
		http.Error(w, "bad request", 400)
		return
	}
	ticket := input.Parameters["ticket"][0]
	raw, _ := base64.RawURLEncoding.DecodeString(ticket)
	var grant struct{ Box string }
	_ = json.Unmarshal(raw, &grant)
	m.fleet.mu.Lock()
	instance := m.fleet.instances[grant.Box]
	m.fleet.mu.Unlock()
	if instance == nil || fmt.Sprintf("i-%d", instance.num) != input.InstanceIds[0] {
		http.Error(w, "bad binding", http.StatusForbidden)
		return
	}
	m.mu.Lock()
	id := fmt.Sprintf("00000000-0000-0000-0000-%012d", len(m.status)+1)
	m.status[id] = "InProgress"
	m.mu.Unlock()
	m.group.Go(func() {
		cmd := exec.Command(m.fleet.bin, "relay", ticket)
		cmd.Env = append(os.Environ(), "TMPDIR=/tmp")
		err := cmd.Run()
		m.mu.Lock()
		defer m.mu.Unlock()
		if err != nil {
			m.status[id] = "Failed"
			var exit *exec.ExitError
			if errors.As(err, &exit) && exit.ExitCode() == testboxguest.RetryUpload {
				m.status[id] = "UploadFailed"
			}
		} else {
			m.status[id] = "Success"
		}
	})
	_ = json.NewEncoder(w).Encode(map[string]any{"Command": map[string]string{"CommandId": id}})
}

func makeSession(t *testing.T, endpoint, token string) *mcp.ClientSession {
	t.Helper()
	client := mcp.NewClient(&mcp.Implementation{Name: "external-agent", Version: "1"}, nil)
	s, err := client.Connect(t.Context(), &mcp.StreamableClientTransport{Endpoint: endpoint + "/mcp", HTTPClient: &http.Client{Transport: authTransport{token}}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func invoke(t *testing.T, s *mcp.ClientSession, name string, args map[string]any) map[string]any {
	t.Helper()
	r, err := s.CallTool(t.Context(), &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil || r.IsError {
		t.Fatalf("%s: %v %v", name, r, err)
	}
	var data map[string]any
	if err = json.Unmarshal([]byte(r.Content[0].(*mcp.TextContent).Text), &data); err != nil {
		t.Fatal(err)
	}
	return data
}

func until(t *testing.T, fn func() bool) {
	t.Helper()
	deadline := time.Now().Add(12 * time.Second)
	for !fn() {
		if time.Now().After(deadline) {
			t.Fatal("deadline waiting for fixture")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestEndToEnd(t *testing.T) {
	t.Setenv("AWS_EC2_METADATA_DISABLED", "true")
	ctx := t.Context()
	root, err := os.MkdirTemp("/tmp", "rf-tbx-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(root) })
	source := filepath.Join(root, "source")
	gitFixture(t, root, "init", "-q", source)
	file := filepath.Join(source, "value")
	if err = os.WriteFile(file, []byte("broken\n"), 0600); err != nil {
		t.Fatal(err)
	}
	gitFixture(t, source, "add", ".")
	gitFixture(t, source, "-c", "user.name=T", "-c", "user.email=t@example.com", "commit", "-qm", "fixture")
	bin := filepath.Join(root, "guest")
	cmd := exec.Command("go", "build", "-o", bin, "../../cmd/testbox")
	if out, e := cmd.CombinedOutput(); e != nil {
		t.Fatal(string(out), e)
	}
	f := &fixtureFleet{root: root, bin: bin, source: source, instances: map[string]*testInstance{}}
	t.Cleanup(func() {
		for _, i := range f.instances {
			i.cancel()
			<-i.done
		}
	})
	m := &mockSystems{files: map[string][]byte{}, status: map[string]string{}, fleet: f}
	objects := httptest.NewServer(http.HandlerFunc(m.objects))
	defer objects.Close()
	ssmAPI := httptest.NewServer(http.HandlerFunc(m.commands))
	defer ssmAPI.Close()
	defer m.group.Wait()
	cfg := aws.Config{Region: "us-east-1", Credentials: credentials.NewStaticCredentialsProvider("mock", "mock", ""), RetryMaxAttempts: 1}
	ops := AWSOperations{Objects: s3.NewFromConfig(cfg, func(o *s3.Options) { o.BaseEndpoint = &objects.URL; o.UsePathStyle = true }), SSM: ssm.NewFromConfig(cfg, func(o *ssm.Options) { o.BaseEndpoint = &ssmAPI.URL }), Bucket: "testbox-bucket", Document: "testbox"}
	now := time.Now()
	storage := newMockDynamo(t)
	service := &Service{Store: storage, Fleet: f, Now: func() time.Time { return now }}
	idp := newIssuer(t)
	verify, err := NewVerifier(ctx, idp.server.URL, testAudience)
	if err != nil {
		t.Fatal(err)
	}
	for _, token := range []string{idp.token(t, "a", "other", now.Add(time.Hour)), idp.token(t, "a", testAudience, now.Add(-time.Hour))} {
		if _, e := verify(ctx, token); e == nil {
			t.Fatal("accepted invalid token")
		}
	}
	endpoint := httptest.NewServer(Handler(service, ops, verify, testAudience, idp.server.URL))
	defer endpoint.Close()
	token := idp.token(t, "alice", testAudience, now.Add(time.Hour))
	session := makeSession(t, endpoint.URL, token)
	launch := map[string]any{"repo": "org/repo", "key": "task"}
	b := invoke(t, session, "launch", launch)
	id := b["id"].(string)
	if again := invoke(t, session, "launch", launch); again["id"] != id {
		t.Fatal(again)
	}
	box := map[string]any{"box": id}
	awaitReady := func(id string) {
		t.Helper()
		until(t, func() bool {
			now = now.Add(30 * time.Second)
			return invoke(t, session, "connect", map[string]any{"box": id})["state"] == Ready
		})
	}
	awaitReady(id)
	op := func(name, key string, extra map[string]any) {
		args := map[string]any{"box": id, "id": key}
		for k, v := range extra {
			args[k] = v
		}
		invoke(t, session, name, args)
	}
	result := func(key string) map[string]any {
		var r map[string]any
		until(t, func() bool {
			r = invoke(t, session, "result", map[string]any{"box": id, "id": key})
			return r["pending"] != true
		})
		return r
	}
	unknown, e := session.CallTool(ctx, &mcp.CallToolParams{Name: "result", Arguments: map[string]any{"box": id, "id": "absent"}})
	if e != nil || !unknown.IsError {
		t.Fatal("missing operation returned pending", e)
	}
	command := "test -f setup-complete && grep -qx fixed value"
	op("run", "fails", map[string]any{"command": command})
	if r := result("fails"); r["exit_code"] == float64(0) {
		t.Fatal(r)
	}
	if err = os.WriteFile(file, []byte("fixed\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(source, "large.txt"), []byte(strings.Repeat("a", 4<<20)), 0600); err != nil {
		t.Fatal(err)
	}
	patch := syncArgs(t, source, id, "patch")
	op("sync", "patch", map[string]any{"base": patch.Base, "patch_base64": patch.PatchBase64})
	if r := result("patch"); r["exit_code"] != float64(0) {
		t.Fatal(r)
	}
	op("run", "passes", map[string]any{"command": "test ! -e executed && touch executed && sleep 1 && " + command})
	op("host_stats", "stats", nil)
	if r := result("stats"); r["exit_code"] != float64(0) {
		t.Fatal(r)
	}
	_ = session.Close()
	replica := httptest.NewServer(Handler(&Service{Store: storage, Fleet: f, Now: service.Now}, ops, verify, testAudience, idp.server.URL))
	defer replica.Close()
	session = makeSession(t, replica.URL, token)
	if r := result("passes"); r["exit_code"] != float64(0) {
		t.Fatal(r)
	}
	op("run", "long", map[string]any{"command": "touch active; sleep 90"})
	until(t, func() bool {
		_, statErr := os.Stat(filepath.Join(f.instances[id].dir, "repo", "active"))
		return statErr == nil
	})
	op("cancel", "cancel-long", map[string]any{"target": "long"})
	if r := result("cancel-long"); r["exit_code"] != float64(0) {
		t.Fatal(r)
	}
	if r := result("long"); r["exit_code"] == float64(0) {
		t.Fatal("command survived cancellation", r)
	}
	bob := makeSession(t, endpoint.URL, idp.token(t, "bob", testAudience, now.Add(time.Hour)))
	denied, e := bob.CallTool(ctx, &mcp.CallToolParams{Name: "stop", Arguments: box})
	if e != nil || !denied.IsError {
		t.Fatal("unauthorized stop", e)
	}
	invoke(t, session, "stop", box)
	invoke(t, session, "stop", box)
	until(t, func() bool { return invoke(t, session, "connect", box)["state"] == Closed })
	if len(f.instances) != 1 || !f.instances[id].terminated {
		t.Fatal("termination unconfirmed")
	}
	launch["key"] = "abandoned"
	b = invoke(t, session, "launch", launch)
	second := b["id"].(string)
	awaitReady(second)
	now = now.Add(Idle + time.Second)
	for range 2 {
		if err = service.Sweep(ctx, ops); err != nil {
			t.Fatal(err)
		}
	}
	if !f.instances[second].terminated || f.instances[id].num == f.instances[second].num {
		t.Fatal("abandoned instance was retained or reused")
	}
}
