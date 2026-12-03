package client

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/urfave/cli/v3"
)

func TestConnectURL(t *testing.T) {
	for _, address := range []string{"localhost:8080", "http://localhost:8080/", "ws://localhost:8080/api/v1/connect"} {
		got, err := connectURL(address)
		if err != nil || got != "ws://localhost:8080/api/v1/connect" {
			t.Fatalf("%q: %q, %v", address, got, err)
		}
	}
	got, err := connectURL("https://gateway.example.test")
	if err != nil || got != "wss://gateway.example.test/api/v1/connect" {
		t.Fatalf("HTTPS conversion: %q, %v", got, err)
	}
	for _, address := range []string{"", "ftp://example.test", "http://", "http://example.test/wrong"} {
		if _, err := connectURL(address); err == nil {
			t.Fatalf("accepted %q", address)
		}
	}
}

func TestDialReportsRefusedToken(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "no", http.StatusUnauthorized)
	}))
	defer srv.Close()
	if _, err := Dial(context.Background(), Options{Server: srv.URL, Token: "bad"}); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("expected ErrUnauthorized, got %v", err)
	}
}

func TestParseTarget(t *testing.T) {
	for arg, want := range map[string]TunnelSpec{
		"3000":           {Port: 3000},
		"localhost:5173": {Host: "localhost", Port: 5173},
		"app:8080":       {Host: "app", Port: 8080},
		"[::1]:80":       {Host: "::1", Port: 80},
	} {
		got, err := parseTarget(arg)
		if err != nil || got != want {
			t.Fatalf("%q: %+v, %v", arg, got, err)
		}
	}
	for _, arg := range []string{"", "abc", "0", "65536", ":3000", "host:", "host:x"} {
		if _, err := parseTarget(arg); err == nil {
			t.Fatalf("accepted %q", arg)
		}
	}
}

func TestCLIRejectsInvalidArgs(t *testing.T) {
	for _, args := range [][]string{{"http"}, {"http", "abc"}, {"http", "0"}, {"http", "65536"}, {"http", "3000", "4000"}} {
		if err := RunCLI(context.Background(), append([]string{"tritunnel"}, args...)); err == nil {
			t.Fatalf("accepted args %v", args)
		}
	}
}

func TestOptionsPrecedence(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	if err := os.WriteFile(path, []byte(`{"server":"https://file.example.test","token":"from-file"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	resolve := func(args ...string) (Options, error) {
		var got Options
		cmd := &cli.Command{Flags: rootFlags(), Action: func(ctx context.Context, cmd *cli.Command) error {
			var err error
			got, err = options(cmd)
			return err
		}}
		err := cmd.Run(context.Background(), append([]string{"tritunnel"}, args...))
		return got, err
	}
	t.Setenv("TRITUNNEL_SERVER", "")
	os.Unsetenv("TRITUNNEL_SERVER")
	t.Setenv("TRITUNNEL_TOKEN", "")
	os.Unsetenv("TRITUNNEL_TOKEN")
	got, err := resolve("--config", path)
	if err != nil || got != (Options{Server: "https://file.example.test", Token: "from-file"}) {
		t.Fatalf("file values: %+v, %v", got, err)
	}
	t.Setenv("TRITUNNEL_TOKEN", "from-env")
	got, err = resolve("--config", path)
	if err != nil || got.Token != "from-env" || got.Server != "https://file.example.test" {
		t.Fatalf("environment over file: %+v, %v", got, err)
	}
	got, err = resolve("--config", path, "--server", "http://flag.example.test", "--token", "from-flag")
	if err != nil || got != (Options{Server: "http://flag.example.test", Token: "from-flag"}) {
		t.Fatalf("flags over everything: %+v, %v", got, err)
	}
	if _, err := resolve("--config", filepath.Join(dir, "missing.json")); err == nil {
		t.Fatal("an explicit missing config file was accepted")
	}
	if err := os.WriteFile(path, []byte(`{`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := resolve("--config", path); err == nil {
		t.Fatal("invalid JSON was accepted")
	}
}
