package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/hashicorp/yamux"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"tritunnel/internal/client"
	"tritunnel/internal/protocol"
	"tritunnel/internal/transport"
)

const testDomain = "tunnel.example.test"

func testGateway(t *testing.T, tokens ...string) (*Server, string) {
	t.Helper()
	s, err := New(Config{PublicURL: "http://" + testDomain, Tokens: tokens, Logger: log.New(io.Discard, "", 0)})
	if err != nil {
		t.Fatal(err)
	}
	httpServer := httptest.NewServer(s)
	t.Cleanup(func() { s.Close(); httpServer.Close() })
	return s, httpServer.URL
}

func dial(t *testing.T, gateway string, token string) *client.Session {
	t.Helper()
	session, err := client.Dial(context.Background(), client.Options{Server: gateway, Token: token})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = session.Close() })
	return session
}

// echoBackend reports what it received as JSON.
func echoBackend(t *testing.T) (*httptest.Server, int) {
	t.Helper()
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		w.Header().Add("Set-Cookie", "a=1")
		w.Header().Add("Set-Cookie", "b=2")
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(map[string]string{
			"method": r.Method, "uri": r.RequestURI, "host": r.Host, "body": string(body),
			"forwarded_host": r.Header.Get("X-Forwarded-Host"), "test": r.Header.Get("X-Test"),
			"authorization": r.Header.Get("Authorization"),
		})
	}))
	t.Cleanup(backend.Close)
	return backend, backend.Listener.Addr().(*net.TCPAddr).Port
}

func get(t *testing.T, gateway, host, path string) (*http.Response, string) {
	t.Helper()
	request, err := http.NewRequest(http.MethodGet, gateway+path, nil)
	if err != nil {
		t.Fatal(err)
	}
	request.Host = host
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	body, _ := io.ReadAll(response.Body)
	return response, string(body)
}

func TestHTTPRoundTrip(t *testing.T) {
	_, gateway := testGateway(t)
	_, port := echoBackend(t)
	tunnel, err := dial(t, gateway, "").Expose(context.Background(), client.TunnelSpec{Port: port, Subdomain: "app"})
	if err != nil {
		t.Fatal(err)
	}
	if tunnel.URL != "http://app."+testDomain || tunnel.Subdomain != "app" {
		t.Fatalf("tunnel: %+v", tunnel)
	}
	request, _ := http.NewRequest(http.MethodPost, gateway+"/users?limit=2&q=a%2Fb", strings.NewReader("hello"))
	request.Host = "APP.tunnel.example.test."
	request.Header.Set("X-Test", "kept")
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	var got map[string]string
	if err := json.NewDecoder(response.Body).Decode(&got); err != nil {
		t.Fatal(err)
	}
	want := map[string]string{
		"method": "POST", "uri": "/users?limit=2&q=a%2Fb", "host": fmt.Sprintf("localhost:%d", port), "body": "hello",
		"forwarded_host": "APP.tunnel.example.test.", "test": "kept",
	}
	for key, value := range want {
		if got[key] != value {
			t.Errorf("%s = %q, want %q", key, got[key], value)
		}
	}
	if response.StatusCode != http.StatusCreated || len(response.Header.Values("Set-Cookie")) != 2 {
		t.Fatalf("status %d, cookies %v", response.StatusCode, response.Header.Values("Set-Cookie"))
	}
	// Control paths on a tunnel hostname belong to the application.
	if _, body := get(t, gateway, "app."+testDomain, "/health"); !strings.Contains(body, `"uri":"/health"`) {
		t.Fatalf("/health on a tunnel host did not reach the application: %s", body)
	}
}

func TestErrorPages(t *testing.T) {
	_, gateway := testGateway(t)
	if response, body := get(t, gateway, "missing."+testDomain, "/"); response.StatusCode != http.StatusNotFound || !strings.Contains(body, "missing."+testDomain) {
		t.Fatalf("unknown tunnel: %d %s", response.StatusCode, body)
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := listener.Addr().(*net.TCPAddr).Port
	_ = listener.Close()
	if _, err := dial(t, gateway, "").Expose(context.Background(), client.TunnelSpec{Port: port, Subdomain: "down"}); err != nil {
		t.Fatal(err)
	}
	if response, body := get(t, gateway, "down."+testDomain, "/"); response.StatusCode != http.StatusBadGateway || !strings.Contains(body, fmt.Sprint(port)) {
		t.Fatalf("stopped local service: %d %s", response.StatusCode, body)
	}
	// Hosts outside the tunnel domain reach the control endpoints.
	for _, host := range []string{testDomain, "localhost", "a.b." + testDomain, "evil-" + testDomain} {
		if response, body := get(t, gateway, host, "/health"); response.StatusCode != http.StatusOK || body != `{"status":"ok"}` {
			t.Fatalf("health on %s: %d %s", host, response.StatusCode, body)
		}
	}
}

func TestWebSocketThroughTunnel(t *testing.T) {
	_, gateway := testGateway(t)
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		for {
			kind, data, err := conn.ReadMessage()
			if err != nil {
				return
			}
			_ = conn.WriteMessage(kind, append([]byte("echo:"), data...))
		}
	}))
	defer backend.Close()
	port := backend.Listener.Addr().(*net.TCPAddr).Port
	if _, err := dial(t, gateway, "").Expose(context.Background(), client.TunnelSpec{Port: port, Subdomain: "ws"}); err != nil {
		t.Fatal(err)
	}
	conn, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(gateway, "http")+"/hmr", http.Header{"Host": {"ws." + testDomain}})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	for i := range 3 {
		if err := conn.WriteMessage(websocket.TextMessage, []byte(fmt.Sprint(i))); err != nil {
			t.Fatal(err)
		}
		_, data, err := conn.ReadMessage()
		if err != nil || string(data) != fmt.Sprintf("echo:%d", i) {
			t.Fatalf("message %d: %q, %v", i, data, err)
		}
	}
}

func TestConcurrentRequestsAndLargeBodies(t *testing.T) {
	_, gateway := testGateway(t)
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/big" {
			_, _ = io.Copy(w, io.LimitReader(neverEnding('x'), 5<<20))
			return
		}
		time.Sleep(time.Duration(len(r.URL.Path)%7) * time.Millisecond)
		_, _ = io.WriteString(w, r.URL.Path)
	}))
	defer backend.Close()
	port := backend.Listener.Addr().(*net.TCPAddr).Port
	if _, err := dial(t, gateway, "").Expose(context.Background(), client.TunnelSpec{Port: port, Subdomain: "busy"}); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	errs := make(chan error, 64)
	for i := range 64 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			path := fmt.Sprintf("/request-%d", i)
			request, _ := http.NewRequest(http.MethodGet, gateway+path, nil)
			request.Host = "busy." + testDomain
			response, err := http.DefaultClient.Do(request)
			if err != nil {
				errs <- err
				return
			}
			defer response.Body.Close()
			body, _ := io.ReadAll(response.Body)
			if string(body) != path {
				errs <- fmt.Errorf("%s answered %q", path, body)
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
	if _, body := get(t, gateway, "busy."+testDomain, "/big"); len(body) != 5<<20 {
		t.Fatalf("large body: %d bytes", len(body))
	}
}

type neverEnding byte

func (b neverEnding) Read(p []byte) (int, error) {
	for i := range p {
		p[i] = byte(b)
	}
	return len(p), nil
}

func TestAuthentication(t *testing.T) {
	s, gateway := testGateway(t, "secret-1", "secret-2")
	for _, token := range []string{"", "wrong", "secret"} {
		if _, err := client.Dial(context.Background(), client.Options{Server: gateway, Token: token}); !errors.Is(err, client.ErrUnauthorized) {
			t.Fatalf("token %q: %v", token, err)
		}
	}
	waitCounts(t, s, 0, 0)
	dial(t, gateway, "secret-2")
	waitCounts(t, s, 1, 0)
}

func TestSubdomainsAreExclusive(t *testing.T) {
	s, gateway := testGateway(t)
	_, port := echoBackend(t)
	first, second := dial(t, gateway, ""), dial(t, gateway, "")
	ctx := context.Background()
	tunnel, err := first.Expose(ctx, client.TunnelSpec{Port: port, Subdomain: "demo"})
	if err != nil {
		t.Fatal(err)
	}
	try := func(spec client.TunnelSpec) error {
		_, err := second.Expose(ctx, spec)
		return err
	}
	expectError(t, try(client.TunnelSpec{Port: port, Subdomain: "demo"}), protocol.CodeSubdomainTaken)
	expectError(t, try(client.TunnelSpec{Port: port, Subdomain: "Bad_Name"}), protocol.CodeInvalidTunnel)
	expectError(t, try(client.TunnelSpec{Port: port, Subdomain: "-x"}), protocol.CodeInvalidTunnel)
	expectError(t, try(client.TunnelSpec{Port: port, Host: "a b"}), protocol.CodeInvalidTunnel)
	expectError(t, second.CloseTunnel(ctx, tunnel.ID), protocol.CodeUnknownTunnel)
	if err := first.CloseTunnel(ctx, tunnel.ID); err != nil {
		t.Fatal(err)
	}
	if response, _ := get(t, gateway, "demo."+testDomain, "/"); response.StatusCode != http.StatusNotFound {
		t.Fatalf("closed tunnel answered %d", response.StatusCode)
	}
	if _, err := second.Expose(ctx, client.TunnelSpec{Port: port, Subdomain: "demo"}); err != nil {
		t.Fatalf("freed subdomain: %v", err)
	}
	random, err := second.Expose(ctx, client.TunnelSpec{Port: port})
	if err != nil || len(random.Subdomain) != 10 {
		t.Fatalf("random subdomain: %+v, %v", random, err)
	}
	waitCounts(t, s, 2, 2)
}

func expectError(t *testing.T, err error, code string) {
	t.Helper()
	var gatewayErr *client.GatewayError
	if !errors.As(err, &gatewayErr) || gatewayErr.Code != code {
		t.Fatalf("got %v, want gateway error %q", err, code)
	}
}

func TestProtocolErrors(t *testing.T) {
	_, gateway := testGateway(t)
	ws, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(gateway, "http")+"/api/v1/connect", nil)
	if err != nil {
		t.Fatal(err)
	}
	session, err := yamux.Client(transport.NewConn(ws), transport.Config())
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	control, err := session.Open()
	if err != nil {
		t.Fatal(err)
	}
	_ = control.SetDeadline(time.Now().Add(5 * time.Second))
	encoder, decoder := json.NewEncoder(control), json.NewDecoder(control)
	send := func(kind string, payload any) protocol.Message {
		t.Helper()
		message, _ := protocol.NewMessage(kind, "req", payload)
		if err := encoder.Encode(message); err != nil {
			t.Fatal(err)
		}
		var response protocol.Message
		if err := decoder.Decode(&response); err != nil {
			t.Fatal(err)
		}
		return response
	}
	code := func(response protocol.Message) string {
		var failure protocol.ErrorPayload
		_ = json.Unmarshal(response.Payload, &failure)
		return failure.Code
	}
	for _, step := range []struct {
		kind    string
		payload any
		want    string
	}{
		{protocol.CreateTunnel, protocol.CreateTunnelPayload{Protocol: "http", Port: 3000}, protocol.CodeNotRegistered},
		{protocol.Register, nil, ""},
		{protocol.Register, nil, protocol.CodeAlreadyRegistered},
		{protocol.CreateTunnel, protocol.CreateTunnelPayload{Protocol: "tcp", Port: 3000}, protocol.CodeInvalidTunnel},
		{protocol.CreateTunnel, protocol.CreateTunnelPayload{Protocol: "http", Port: 65536}, protocol.CodeInvalidTunnel},
		{protocol.CreateTunnel, map[string]any{"port": "abc"}, protocol.CodeInvalidPayload},
		{"unknown", nil, protocol.CodeUnknownType},
	} {
		if got := code(send(step.kind, step.payload)); got != step.want {
			t.Fatalf("%s %v: code %q, want %q", step.kind, step.payload, got, step.want)
		}
	}
}

func TestDisconnectAndShutdownCleanUp(t *testing.T) {
	s, gateway := testGateway(t)
	_, port := echoBackend(t)
	sessions := make([]*client.Session, 6)
	for i := range sessions {
		sessions[i] = dial(t, gateway, "")
		for range 2 {
			if _, err := sessions[i].Expose(context.Background(), client.TunnelSpec{Port: port}); err != nil {
				t.Fatal(err)
			}
		}
	}
	waitCounts(t, s, 6, 12)
	_ = sessions[0].Close()
	waitCounts(t, s, 5, 10)
	s.Close()
	for _, session := range sessions[1:] {
		select {
		case <-session.Done():
		case <-time.After(5 * time.Second):
			t.Fatal("shutdown left a session open")
		}
	}
	waitCounts(t, s, 0, 0)
}

func TestSupervisorRestoresTunnelsAfterDrop(t *testing.T) {
	s, gateway := testGateway(t)
	_, port := echoBackend(t)
	supervisor := client.NewSupervisor(client.Options{Server: gateway}, t.Logf)
	supervisor.MinBackoff = 10 * time.Millisecond
	defer supervisor.Shutdown()
	tunnel, err := supervisor.Expose(context.Background(), client.TunnelSpec{Port: port, Subdomain: "keep"})
	if err != nil {
		t.Fatal(err)
	}
	if again, err := supervisor.Expose(context.Background(), client.TunnelSpec{Port: port, Subdomain: "keep"}); err != nil || again.ID != tunnel.ID {
		t.Fatalf("repeated expose: %+v, %v", again, err)
	}
	// Drop every agent connection without stopping the gateway.
	s.mu.Lock()
	for session := range s.sessions {
		_ = session.Close()
	}
	s.mu.Unlock()
	deadline := time.Now().Add(5 * time.Second)
	for {
		response, _ := get(t, gateway, "keep."+testDomain, "/")
		if response.StatusCode == http.StatusCreated {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("tunnel not restored, last status %d", response.StatusCode)
		}
		time.Sleep(20 * time.Millisecond)
	}
	if list := supervisor.List(); len(list) != 1 || !list[0].Online || list[0].URL != tunnel.URL {
		t.Fatalf("after restore: %+v", list)
	}
	if err := supervisor.Close(context.Background(), "keep"); err != nil {
		t.Fatal(err)
	}
	waitCounts(t, s, 1, 0)
}

func TestMCPTools(t *testing.T) {
	_, gateway := testGateway(t)
	_, port := echoBackend(t)
	supervisor := client.NewSupervisor(client.Options{Server: gateway}, nil)
	defer supervisor.Shutdown()
	ctx := context.Background()
	serverTransport, clientTransport := mcp.NewInMemoryTransports()
	if _, err := client.NewMCPServer(supervisor, "test").Connect(ctx, serverTransport, nil); err != nil {
		t.Fatal(err)
	}
	mcpClient, err := mcp.NewClient(&mcp.Implementation{Name: "test"}, nil).Connect(ctx, clientTransport, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer mcpClient.Close()
	call := func(name string, args map[string]any) map[string]any {
		t.Helper()
		result, err := mcpClient.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: args})
		if err != nil {
			t.Fatal(err)
		}
		if result.IsError {
			return map[string]any{"error": result.Content[0].(*mcp.TextContent).Text}
		}
		data, _ := json.Marshal(result.StructuredContent)
		var out map[string]any
		_ = json.Unmarshal(data, &out)
		return out
	}
	exposed := call("expose_port", map[string]any{"port": port, "subdomain": "site"})
	if exposed["url"] != "http://site."+testDomain || exposed["listening"] != true || exposed["protected"] != false {
		t.Fatalf("expose_port: %v", exposed)
	}
	if out := call("expose_port", map[string]any{"port": port, "subdomain": "secret", "password": "mcp password"}); out["protected"] != true {
		t.Fatalf("expose_port with a password: %v", out)
	}
	if out := call("close_tunnel", map[string]any{"subdomain": "secret"}); out["closed"] != "secret" {
		t.Fatalf("close_tunnel: %v", out)
	}
	if response, _ := get(t, gateway, "site."+testDomain, "/"); response.StatusCode != http.StatusCreated {
		t.Fatalf("exposed site answered %d", response.StatusCode)
	}
	if out := call("expose_port", map[string]any{"port": 1, "subdomain": "site"}); out["error"] == nil {
		t.Fatalf("reused subdomain for another port: %v", out)
	}
	if out := call("list_tunnels", nil); len(out["tunnels"].([]any)) != 1 {
		t.Fatalf("list_tunnels: %v", out)
	}
	if out := call("close_tunnel", map[string]any{"subdomain": "site"}); out["closed"] != "site" {
		t.Fatalf("close_tunnel: %v", out)
	}
	if response, _ := get(t, gateway, "site."+testDomain, "/"); response.StatusCode != http.StatusNotFound {
		t.Fatalf("closed site answered %d", response.StatusCode)
	}
}

func TestCLIExposesUntilCancelled(t *testing.T) {
	for _, flag := range []string{"--server", "--addr"} {
		t.Run(flag, func(t *testing.T) {
			s, gateway := testGateway(t)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			result := make(chan error, 1)
			go func() {
				result <- client.RunCLI(ctx, []string{"tritunnel", "--config", writeEmptyConfig(t), flag, gateway, "http", "--subdomain", "cli", "4321"})
			}()
			waitCounts(t, s, 1, 1)
			if _, _, ok := s.manager.route("cli"); !ok {
				t.Fatal("the CLI did not use its subdomain")
			}
			cancel()
			select {
			case err := <-result:
				if err != nil {
					t.Fatal(err)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("CLI did not stop after cancellation")
			}
			waitCounts(t, s, 0, 0)
		})
	}
}

func writeEmptyConfig(t *testing.T) string {
	path := t.TempDir() + "/config.json"
	if err := os.WriteFile(path, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func waitCounts(t *testing.T, s *Server, agents, tunnels int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if a, tu := s.manager.counts(); a == agents && tu == tunnels {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	a, tu := s.manager.counts()
	t.Fatalf("have %d agents and %d tunnels, want %d and %d", a, tu, agents, tunnels)
}

func getAuth(t *testing.T, gateway, host, path, user, password string) (*http.Response, string) {
	t.Helper()
	request, err := http.NewRequest(http.MethodGet, gateway+path, nil)
	if err != nil {
		t.Fatal(err)
	}
	request.Host = host
	request.SetBasicAuth(user, password)
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	body, _ := io.ReadAll(response.Body)
	return response, string(body)
}

func TestPasswordProtectedTunnel(t *testing.T) {
	_, gateway := testGateway(t)
	_, port := echoBackend(t)
	session := dial(t, gateway, "")
	_, err := session.Expose(context.Background(), client.TunnelSpec{Port: port, Subdomain: "short", Password: "1234567"})
	expectError(t, err, protocol.CodeInvalidTunnel)
	tunnel, err := session.Expose(context.Background(), client.TunnelSpec{Port: port, Subdomain: "private", Password: "correct horse"})
	if err != nil {
		t.Fatal(err)
	}
	if !tunnel.Protected {
		t.Fatalf("tunnel not reported as protected: %+v", tunnel)
	}
	host := "private." + testDomain
	response, body := get(t, gateway, host, "/")
	if response.StatusCode != http.StatusUnauthorized || !strings.Contains(response.Header.Get("WWW-Authenticate"), "Basic") || strings.Contains(body, `"uri"`) {
		t.Fatalf("no credentials: %d %q %s", response.StatusCode, response.Header.Get("WWW-Authenticate"), body)
	}
	if response, _ := getAuth(t, gateway, host, "/", "anyone", "wrong password"); response.StatusCode != http.StatusUnauthorized {
		t.Fatalf("wrong password answered %d", response.StatusCode)
	}
	response, body = getAuth(t, gateway, host, "/", "anyone", "correct horse")
	if response.StatusCode != http.StatusCreated || !strings.Contains(body, `"authorization":""`) {
		t.Fatalf("right password: %d %s", response.StatusCode, body)
	}
}

func TestStatusPage(t *testing.T) {
	_, gateway := testGateway(t, "agent-token")
	_, port := echoBackend(t)
	session := dial(t, gateway, "agent-token")
	if _, err := session.Expose(context.Background(), client.TunnelSpec{Port: port, Subdomain: "listed"}); err != nil {
		t.Fatal(err)
	}
	if _, err := session.Expose(context.Background(), client.TunnelSpec{Port: port, Subdomain: "locked", Password: "a long secret"}); err != nil {
		t.Fatal(err)
	}
	get(t, gateway, "listed."+testDomain, "/")
	if response, body := get(t, gateway, testDomain, "/"); response.StatusCode != http.StatusUnauthorized || strings.Contains(body, "listed") {
		t.Fatalf("status page without token: %d %s", response.StatusCode, body)
	}
	if response, _ := getAuth(t, gateway, testDomain, "/", "admin", "wrong"); response.StatusCode != http.StatusUnauthorized {
		t.Fatalf("status page with a wrong token answered %d", response.StatusCode)
	}
	response, body := getAuth(t, gateway, testDomain, "/", "admin", "agent-token")
	if response.StatusCode != http.StatusOK || !strings.Contains(body, "http://listed."+testDomain) || !strings.Contains(body, "2 tunnel(s) open") {
		t.Fatalf("status page: %d %s", response.StatusCode, body)
	}
	request, _ := http.NewRequest(http.MethodGet, gateway+"/api/v1/tunnels", nil)
	request.Host = testDomain
	request.Header.Set("Authorization", "Bearer agent-token")
	apiResponse, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer apiResponse.Body.Close()
	var status struct {
		Agents  int          `json:"agents"`
		Tunnels []TunnelInfo `json:"tunnels"`
	}
	if err := json.NewDecoder(apiResponse.Body).Decode(&status); err != nil {
		t.Fatal(err)
	}
	if status.Agents != 1 || len(status.Tunnels) != 2 {
		t.Fatalf("api: %+v", status)
	}
	listed, locked := status.Tunnels[0], status.Tunnels[1]
	if listed.Subdomain != "listed" || listed.Requests != 1 || listed.LastRequest == nil || listed.Protected || !locked.Protected || locked.Requests != 0 {
		t.Fatalf("api tunnels: %+v", status.Tunnels)
	}
}

func TestSupervisorPasswordChangeRecreatesTunnel(t *testing.T) {
	s, gateway := testGateway(t)
	_, port := echoBackend(t)
	supervisor := client.NewSupervisor(client.Options{Server: gateway}, t.Logf)
	defer supervisor.Shutdown()
	first, err := supervisor.Expose(context.Background(), client.TunnelSpec{Port: port, Subdomain: "site"})
	if err != nil {
		t.Fatal(err)
	}
	second, err := supervisor.Expose(context.Background(), client.TunnelSpec{Port: port, Subdomain: "site", Password: "now private"})
	if err != nil {
		t.Fatal(err)
	}
	if second.ID == first.ID || !second.Protected || second.URL != first.URL {
		t.Fatalf("password change: %+v then %+v", first, second)
	}
	waitCounts(t, s, 1, 1)
	if response, _ := get(t, gateway, "site."+testDomain, "/"); response.StatusCode != http.StatusUnauthorized {
		t.Fatalf("site still public: %d", response.StatusCode)
	}
}

func TestSupervisorClosesIdleTunnels(t *testing.T) {
	s, gateway := testGateway(t)
	_, port := echoBackend(t)
	supervisor := client.NewSupervisor(client.Options{Server: gateway}, t.Logf)
	supervisor.IdleTimeout = 400 * time.Millisecond
	defer supervisor.Shutdown()
	if _, err := supervisor.Expose(context.Background(), client.TunnelSpec{Port: port, Subdomain: "busy"}); err != nil {
		t.Fatal(err)
	}
	// Regular visits keep the tunnel open past its idle timeout.
	for range 10 {
		if response, _ := get(t, gateway, "busy."+testDomain, "/"); response.StatusCode != http.StatusCreated {
			t.Fatalf("visited tunnel answered %d", response.StatusCode)
		}
		time.Sleep(100 * time.Millisecond)
	}
	if list := supervisor.List(); len(list) != 1 {
		t.Fatalf("visited tunnel was closed: %+v", list)
	}
	// Without visitors it closes.
	waitCounts(t, s, 1, 0)
	if list := supervisor.List(); len(list) != 0 {
		t.Fatalf("idle tunnel still kept: %+v", list)
	}
}
