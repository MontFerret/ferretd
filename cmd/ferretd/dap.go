package main

import (
	"context"
	"fmt"
	"os"
	"strings"

	"github.com/rs/zerolog"
	"github.com/spf13/cobra"

	"github.com/MontFerret/ferretd/client"
	ferretdap "github.com/MontFerret/ferretd/internal/dap"
	"github.com/MontFerret/ferretd/internal/runtimes"
	"github.com/MontFerret/ferretd/internal/transport"
)

var (
	runDAP       = serveDAP
	runRemoteDAP = serveRemoteDAP
)

func newDAPCommand() *cobra.Command {
	var logLevelValue string
	var runtimeConfigPath string
	var endpointValue, workspaceID, tokenEnvironment string

	command := &cobra.Command{
		Use:   "dap",
		Short: "Start the debug adapter over stdio",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			flags := cmd.Flags()

			remoteMode := flags.Changed("endpoint") || flags.Changed("workspace-id") || flags.Changed("auth-token-env")
			if remoteMode {
				if flags.Changed("runtime-config") {
					return fmt.Errorf("--runtime-config is mutually exclusive with daemon-connected DAP")
				}

				remote, err := remoteDAPOptions(endpointValue, workspaceID, tokenEnvironment, flags.Changed("auth-token-env"))
				if err != nil {
					return err
				}

				logger, err := newLogger(cmd.ErrOrStderr(), logLevel(logLevelValue))
				if err != nil {
					return err
				}

				return runRemoteDAP(cmd.Context(), logger, remote)
			}

			configuration, err := loadRuntimeConfig(cmd.Context(), runtimeConfigPath, flags.Changed("runtime-config"))
			if err != nil {
				return err
			}

			logger, err := newLogger(cmd.ErrOrStderr(), logLevel(logLevelValue))
			if err != nil {
				return err
			}

			return runDAP(cmd.Context(), logger, configuration)
		},
	}
	command.Flags().StringVar(&endpointValue, "endpoint", "", "local daemon endpoint URL")
	command.Flags().StringVar(&workspaceID, "workspace-id", "", "existing daemon workspace ID")
	command.Flags().StringVar(&tokenEnvironment, "auth-token-env", "", "environment variable containing the TCP bearer token")
	command.Flags().StringVar(&runtimeConfigPath, "runtime-config", "", "runtime definitions JSON file")
	command.Flags().StringVar(
		&logLevelValue,
		"log-level",
		defaultLogLevel.String(),
		"log level (debug, info, warn, error)",
	)

	return command
}

func serveDAP(ctx context.Context, logger *zerolog.Logger, configuration runtimes.Config) error {
	server, err := ferretdap.New(os.Stdin, os.Stdout, ferretdap.Options{Logger: logger, RuntimeConfig: configuration})

	return runDAPServer(ctx, server, err)
}

func serveRemoteDAP(ctx context.Context, logger *zerolog.Logger, remote ferretdap.RemoteOptions) error {
	server, err := ferretdap.NewRemote(os.Stdin, os.Stdout, ferretdap.Options{Logger: logger}, remote)

	return runDAPServer(ctx, server, err)
}

func remoteDAPOptions(endpointValue, workspaceID, tokenEnvironment string, hasTokenFlag bool) (ferretdap.RemoteOptions, error) {
	if endpointValue == "" || strings.TrimSpace(workspaceID) == "" {
		return ferretdap.RemoteOptions{}, fmt.Errorf("daemon-connected DAP requires --endpoint and --workspace-id")
	}

	parsed, err := transport.ParseEndpoint(endpointValue)
	if err != nil {
		// URL parse failures can contain user-supplied credentials.
		return ferretdap.RemoteOptions{}, client.ErrInvalidEndpoint
	}

	if hasTokenFlag && tokenEnvironment == "" {
		return ferretdap.RemoteOptions{}, fmt.Errorf("--auth-token-env must name a nonempty environment variable")
	}

	token, err := resolveBearerToken(parsed, tokenEnvironment)
	if err != nil {
		return ferretdap.RemoteOptions{}, err
	}

	endpoint, err := client.ParseEndpoint(parsed.String())
	if err != nil {
		return ferretdap.RemoteOptions{}, err
	}

	options := []client.Option{client.WithEndpoint(endpoint)}

	if token != "" {
		options = append(options, client.WithBearerToken(token))
	}

	return ferretdap.RemoteOptions{WorkspaceID: workspaceID, Dial: options}, nil
}

func runDAPServer(ctx context.Context, server *ferretdap.Server, err error) error {
	if err != nil {
		return fmt.Errorf("create DAP server: %w", err)
	}

	if err := server.Run(ctx); err != nil {
		return fmt.Errorf("run DAP server: %w", err)
	}

	return nil
}
