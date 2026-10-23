package client

import (
	"context"
	"fmt"
	"strconv"

	"tritunnel/internal/protocol"

	"github.com/urfave/cli/v3"
)

func RunCLI(ctx context.Context, args []string) error {
	cmd := &cli.Command{
		Name:    "tritunnel",
		Usage:   "Create an HTTP tunnel session",
		Version: "0.2.0-dev",
		Flags: []cli.Flag{
			&cli.StringFlag{Name: "server", Aliases: []string{"addr"}, Value: "http://localhost:8080", Usage: "gateway address"},
		},
		Commands: []*cli.Command{
			{Name: "version", Action: func(ctx context.Context, cmd *cli.Command) error {
				_, err := fmt.Fprintln(cmd.Root().Writer, cmd.Root().Version)
				return err
			}},
			{Name: "http", ArgsUsage: "PORT", Usage: "Register an HTTP tunnel (HTTP forwarding comes later)", Action: func(ctx context.Context, cmd *cli.Command) error {
				if cmd.Args().Len() != 1 {
					return fmt.Errorf("usage: tritunnel http PORT")
				}
				port, err := strconv.Atoi(cmd.Args().First())
				if err != nil {
					return fmt.Errorf("port must be an integer between 1 and 65535")
				}
				return Run(ctx, Config{Server: cmd.String("server"), Port: port}, func(tunnel protocol.TunnelCreatedPayload) {
					fmt.Fprintf(cmd.Root().Writer, "Tunnel registered: %s\nHostname: %s\nTarget: http://localhost:%d\nHTTP forwarding is not implemented yet.\n", tunnel.ID, tunnel.Hostname, port)
				})
			}},
		},
	}
	return cmd.Run(ctx, args)
}
