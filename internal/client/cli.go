package client

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strconv"
	"strings"
	"time"

	"github.com/urfave/cli/v3"
)

const defaultServer = "http://localhost:8080"

func RunCLI(ctx context.Context, args []string) error {
	cmd := &cli.Command{
		Name:    "tritunnel",
		Usage:   "Expose local web services through a Tritunnel gateway",
		Version: "0.4.0",
		Flags:   rootFlags(),
		Commands: []*cli.Command{
			{Name: "version", Usage: "Print the version", Action: func(ctx context.Context, cmd *cli.Command) error {
				_, err := fmt.Fprintln(cmd.Root().Writer, cmd.Root().Version)
				return err
			}},
			{
				Name:      "http",
				ArgsUsage: "PORT | HOST:PORT",
				Usage:     "Expose a local HTTP service until interrupted",
				Flags: []cli.Flag{
					&cli.StringFlag{Name: "subdomain", Aliases: []string{"s"}, Usage: "fixed subdomain (random by default)"},
					&cli.StringFlag{Name: "password", Usage: "require this password from visitors (HTTP Basic auth, any user name)", Sources: cli.EnvVars("TRITUNNEL_PASSWORD")},
				},
				Action: runHTTP,
			},
			{
				Name:  "mcp",
				Usage: "Run an MCP server whose tools open and close tunnels",
				Flags: []cli.Flag{
					&cli.StringFlag{Name: "listen", Usage: "serve MCP over HTTP on this address (path /mcp); stdio when empty", Sources: cli.EnvVars("TRITUNNEL_MCP_LISTEN")},
					&cli.StringFlag{Name: "mcp-token", Usage: "bearer token required by the HTTP MCP endpoint", Sources: cli.EnvVars("TRITUNNEL_MCP_TOKEN")},
					&cli.DurationFlag{Name: "idle-timeout", Value: 24 * time.Hour, Usage: "close tunnels without visitors for this long (0 keeps them)", Sources: cli.EnvVars("TRITUNNEL_IDLE_TIMEOUT")},
				},
				Action: runMCP,
			},
		},
	}
	return cmd.Run(ctx, args)
}

func rootFlags() []cli.Flag {
	return []cli.Flag{
		&cli.StringFlag{Name: "server", Aliases: []string{"addr"}, Value: defaultServer, Usage: "gateway address", Sources: cli.EnvVars("TRITUNNEL_SERVER")},
		&cli.StringFlag{Name: "token", Usage: "agent token", Sources: cli.EnvVars("TRITUNNEL_TOKEN")},
		&cli.StringFlag{Name: "config", Usage: "JSON config file (default: ./config.json, then the user config directory)", Sources: cli.EnvVars("TRITUNNEL_CONFIG")},
	}
}

// options merges flags and environment variables over the config file.
func options(cmd *cli.Command) (Options, error) {
	file, err := loadConfig(cmd.String("config"))
	if err != nil {
		return Options{}, err
	}
	result := Options{Server: file.Server, Token: file.Token}
	if cmd.IsSet("server") || result.Server == "" {
		result.Server = cmd.String("server")
	}
	if cmd.IsSet("token") {
		result.Token = cmd.String("token")
	}
	if _, err := connectURL(result.Server); err != nil {
		return Options{}, err
	}
	return result, nil
}

func runHTTP(ctx context.Context, cmd *cli.Command) error {
	if cmd.Args().Len() != 1 {
		return errors.New("usage: tritunnel http [--subdomain NAME] [--password SECRET] PORT|HOST:PORT")
	}
	spec, err := parseTarget(cmd.Args().First())
	if err != nil {
		return err
	}
	spec.Subdomain = strings.ToLower(cmd.String("subdomain"))
	spec.Password = cmd.String("password")
	opts, err := options(cmd)
	if err != nil {
		return err
	}
	out, errOut := cmd.Root().Writer, cmd.Root().ErrWriter
	supervisor := NewSupervisor(opts, func(format string, args ...any) {
		fmt.Fprintf(errOut, format+"\n", args...)
	})
	defer supervisor.Shutdown()
	tunnel, err := supervisor.Expose(ctx, spec)
	if err != nil {
		if ctx.Err() != nil {
			return nil
		}
		return err
	}
	protected := ""
	if tunnel.Protected {
		protected = " (password protected)"
	}
	fmt.Fprintf(out, "Forwarding %s -> http://%s%s\nPress Ctrl+C to stop.\n", tunnel.URL, tunnel.Target, protected)
	<-ctx.Done()
	return nil
}

// parseTarget accepts "3000", "localhost:3000" or "app:3000".
func parseTarget(arg string) (TunnelSpec, error) {
	host, portText := "", arg
	if strings.Contains(arg, ":") {
		var err error
		host, portText, err = net.SplitHostPort(arg)
		if err != nil || host == "" {
			return TunnelSpec{}, fmt.Errorf("target must be PORT or HOST:PORT, got %q", arg)
		}
	}
	port, err := strconv.Atoi(portText)
	if err != nil || port < 1 || port > 65535 {
		return TunnelSpec{}, errors.New("port must be an integer between 1 and 65535")
	}
	return TunnelSpec{Host: host, Port: port}, nil
}
