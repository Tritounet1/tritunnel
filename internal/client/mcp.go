package client

import (
	"context"
	"crypto/subtle"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/urfave/cli/v3"
)

type exposeInput struct {
	Port      int    `json:"port" jsonschema:"TCP port of the local web server to publish"`
	Subdomain string `json:"subdomain,omitempty" jsonschema:"stable name for the public URL: lowercase letters, digits and inner hyphens; random when omitted"`
	Host      string `json:"host,omitempty" jsonschema:"host the web server listens on, seen from this machine; defaults to localhost"`
	Password  string `json:"password,omitempty" jsonschema:"optional password (8 to 128 characters) visitors must enter, with any user name, before seeing the site; omit for a public site"`
}

type exposeOutput struct {
	URL       string `json:"url" jsonschema:"public HTTPS URL of the site"`
	Subdomain string `json:"subdomain"`
	Target    string `json:"target" jsonschema:"local address the tunnel forwards to"`
	Listening bool   `json:"listening" jsonschema:"whether something answered on the local address when the tunnel was created"`
	Protected bool   `json:"protected" jsonschema:"whether visitors must enter the password"`
	Note      string `json:"note,omitempty"`
}

type listOutput struct {
	Tunnels []TunnelStatus `json:"tunnels"`
}

type closeInput struct {
	Subdomain string `json:"subdomain" jsonschema:"subdomain of the tunnel to close"`
}

type closeOutput struct {
	Closed string `json:"closed"`
}

// NewMCPServer returns an MCP server whose tools manage supervisor's tunnels.
func NewMCPServer(supervisor *Supervisor, version string) *mcp.Server {
	lifetime := "The site keeps the same URL while the tunnel stays open; close it with close_tunnel when done."
	if supervisor.IdleTimeout > 0 {
		lifetime = fmt.Sprintf("The site keeps the same URL while the tunnel stays open. A tunnel without visitors for %s closes by itself; close it with close_tunnel when done.", supervisor.IdleTimeout)
	}
	server := mcp.NewServer(&mcp.Implementation{Name: "tritunnel", Version: version}, &mcp.ServerOptions{
		Instructions: "Publish web servers running on this machine at a public HTTPS URL. " +
			"Start the web server first, then call expose_port with its port and a short subdomain. " +
			"Pass a password when the site should not be public. " + lifetime,
	})
	mcp.AddTool(server, &mcp.Tool{
		Name: "expose_port",
		Description: "Publish a local web server at https://<subdomain>.<gateway domain>. Calling it again with the same subdomain and port returns the existing URL " +
			"(or recreates the tunnel when the password changes). With a password, visitors log in with any user name and that password. " +
			"WebSockets and hot reload work through the tunnel; the local server receives Host: localhost:<port>.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in exposeInput) (*mcp.CallToolResult, exposeOutput, error) {
		spec := TunnelSpec{Port: in.Port, Host: strings.TrimSpace(in.Host), Subdomain: strings.ToLower(strings.TrimSpace(in.Subdomain)), Password: in.Password}
		if spec.Port < 1 || spec.Port > 65535 {
			return nil, exposeOutput{}, errors.New("port must be between 1 and 65535")
		}
		tunnel, err := supervisor.Expose(ctx, spec)
		if err != nil {
			return nil, exposeOutput{}, err
		}
		out := exposeOutput{URL: tunnel.URL, Subdomain: tunnel.Subdomain, Target: tunnel.Target, Listening: listening(tunnel.Target), Protected: tunnel.Protected}
		var notes []string
		if !out.Listening {
			notes = append(notes, fmt.Sprintf("Nothing answers on %s yet: visitors get a 502 page until the web server starts there.", tunnel.Target))
		}
		if supervisor.IdleTimeout > 0 {
			notes = append(notes, fmt.Sprintf("The tunnel closes after %s without visitors.", supervisor.IdleTimeout))
		}
		out.Note = strings.Join(notes, " ")
		return nil, out, nil
	})
	mcp.AddTool(server, &mcp.Tool{
		Name:        "list_tunnels",
		Description: "List the tunnels this agent keeps open, with their public URL, local target, whether they are password protected and their last visit.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, _ struct{}) (*mcp.CallToolResult, listOutput, error) {
		return nil, listOutput{Tunnels: supervisor.List()}, nil
	})
	mcp.AddTool(server, &mcp.Tool{
		Name:        "close_tunnel",
		Description: "Close the tunnel for a subdomain. Its public URL stops working; the local web server keeps running.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in closeInput) (*mcp.CallToolResult, closeOutput, error) {
		subdomain := strings.ToLower(strings.TrimSpace(in.Subdomain))
		if err := supervisor.Close(ctx, subdomain); err != nil {
			return nil, closeOutput{}, err
		}
		return nil, closeOutput{Closed: subdomain}, nil
	})
	return server
}

func listening(target string) bool {
	conn, err := net.DialTimeout("tcp", target, time.Second)
	if err != nil {
		return false
	}
	_ = conn.Close()
	return true
}

func runMCP(ctx context.Context, cmd *cli.Command) error {
	opts, err := options(cmd)
	if err != nil {
		return err
	}
	// stdout carries the MCP protocol in stdio mode: log to stderr only.
	logger := log.New(cmd.Root().ErrWriter, "tritunnel: ", log.LstdFlags)
	supervisor := NewSupervisor(opts, logger.Printf)
	supervisor.IdleTimeout = cmd.Duration("idle-timeout")
	defer supervisor.Shutdown()
	server := NewMCPServer(supervisor, cmd.Root().Version)
	listen := cmd.String("listen")
	if listen == "" {
		err := server.Run(ctx, &mcp.StdioTransport{})
		if ctx.Err() != nil {
			return nil
		}
		return err
	}
	handler := http.Handler(mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server }, nil))
	if token := cmd.String("mcp-token"); token != "" {
		handler = requireBearer(token, handler)
	}
	mux := http.NewServeMux()
	mux.Handle("/mcp", handler)
	httpServer := &http.Server{Addr: listen, Handler: mux, ReadHeaderTimeout: 10 * time.Second}
	go func() {
		<-ctx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = httpServer.Shutdown(shutdownCtx)
	}()
	logger.Printf("MCP server listening on http://%s/mcp", listen)
	if err := httpServer.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

func requireBearer(token string, next http.Handler) http.Handler {
	expected := []byte("Bearer " + token)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), expected) != 1 {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		next.ServeHTTP(w, r)
	})
}
