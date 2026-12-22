package cmd

import (
	"context"
	"fmt"
	"os"
	"strings"

	"github.com/databacker/api/go/api"
	log "github.com/sirupsen/logrus"
	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
	"github.com/spf13/viper"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracehttp"
	"go.opentelemetry.io/otel/exporters/stdout/stdouttrace"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"

	"github.com/databacker/mysql-backup/pkg/config"
	"github.com/databacker/mysql-backup/pkg/core"
	"github.com/databacker/mysql-backup/pkg/database"
	"github.com/databacker/mysql-backup/pkg/identity"
	"github.com/databacker/mysql-backup/pkg/remote"
	"github.com/databacker/mysql-backup/pkg/storage/credentials"
)

type execs interface {
	SetLogger(logger *log.Logger)
	GetLogger() *log.Logger
	Dump(ctx context.Context, opts core.DumpOptions) (core.DumpResults, error)
	Restore(ctx context.Context, opts core.RestoreOptions) error
	Prune(ctx context.Context, opts core.PruneOptions) error
	Timer(timerOpts core.TimerOptions, cmd func() error) error
}

type subCommand func(execs, *cmdConfiguration) (*cobra.Command, error)

var subCommands = []subCommand{dumpCmd, restoreCmd, pruneCmd, configCmd}

type cmdConfiguration struct {
	dbconn        *database.Connection
	creds         credentials.Creds
	configuration *api.ConfigSpec
	logger        *log.Logger
}

const (
	defaultPort = 3306
)

func rootCmd(execs execs) (*cobra.Command, error) {
	var (
		v         *viper.Viper
		cmd       *cobra.Command
		cmdConfig = &cmdConfiguration{}
		ctx       = context.Background()
	)
	cmd = &cobra.Command{
		Use:   "mysql-backup",
		Short: "backup or restore one or more mysql-compatible databases",
		Long: `Backup or restore one or more mysql-compatible databases.
		In addition to the provided command-line flag options and environment variables,
		when using s3-storage, supports the following AWS options:
		
		AWS_ACCESS_KEY_ID: AWS Key ID
		AWS_SECRET_ACCESS_KEY: AWS Secret Access Key
		AWS_REGION: Region in which the bucket resides
		AWS_ENDPOINT_URL: Endpoint URL to use instead of default s3.<region>.amazonaws.com
		AWS_PATH_STYLE: Use path-style URLs for S3 requests instead of virtual-hosted-style URLs
		`,
		PersistentPreRunE: func(c *cobra.Command, args []string) error {
			bindFlags(cmd, v)
			var logger = log.New()
			logLevel := v.GetInt("verbose")
			debugSet := v.IsSet("debug")
			if !v.IsSet("verbose") && (v.GetBool("debug") || (debugSet && v.GetString("debug") == "true")) {
				logLevel = 1
			}
			switch logLevel {
			case 0:
				logger.SetLevel(log.InfoLevel)
			case 1:
				logger.SetLevel(log.DebugLevel)
			case 2:
				logger.SetLevel(log.TraceLevel)
			}

			// read the config file, if needed; the structure of the config differs quite some
			// from the necessarily flat env vars/CLI flags, so we can't just use viper's
			// automatic config file support.
			var (
				actualConfig    *api.ConfigSpec
				tracerExporters []sdktrace.SpanExporter
			)

			if configFilePath := v.GetString("config-file"); configFilePath != "" {
				var (
					f   *os.File
					err error
				)
				if f, err = os.Open(configFilePath); err != nil {
					return fmt.Errorf("fatal error config file: %w", err)
				}
				defer func() { _ = f.Close() }()
				actualConfig, err = config.ProcessConfig(f)
				if err != nil {
					return fmt.Errorf("unable to read provided config: %w", err)
				}
			}

			// the structure of our config file is more complex and with relationships than our config/env var
			// so we cannot use a single viper structure, as described above.

			// avoid nil pointer dereference
			if cmdConfig.dbconn == nil {
				cmdConfig.dbconn = &database.Connection{}
			}

			// set up database connection
			if actualConfig != nil {
				if actualConfig.Database != nil {
					if actualConfig.Database.Server != nil && *actualConfig.Database.Server != "" {
						cmdConfig.dbconn.Host = *actualConfig.Database.Server
					}
					if actualConfig.Database.Port != nil && *actualConfig.Database.Port != 0 {
						cmdConfig.dbconn.Port = *actualConfig.Database.Port
					}
					if actualConfig.Database.Credentials.Username != nil && *actualConfig.Database.Credentials.Username != "" {
						cmdConfig.dbconn.User = *actualConfig.Database.Credentials.Username
					}
					if actualConfig.Database.Credentials.Password != nil && *actualConfig.Database.Credentials.Password != "" {
						cmdConfig.dbconn.Pass = *actualConfig.Database.Credentials.Password
					}
				}
				cmdConfig.configuration = actualConfig

				if actualConfig.Telemetry != nil && actualConfig.Telemetry.URL != "" {

					// set up telemetry with tracing
					// get the full URL for telemetry endpoint, based on the base URL in the config, and the fixed telemetry traces subpath.
					// Especially needed in case the endpoint already includes the path.
					u, err := remote.ResolveEngineEndpoint(actualConfig.Telemetry.URL, remote.TelemetryTracesRoute)
					if err != nil {
						return fmt.Errorf("invalid telemetry URL: %w", err)
					}
					// get the signing identity used to sign requests (for authentication to the telemetry service) based on
					// the credentials in the config.
					telemetryIdentity, err := identity.New(actualConfig.Telemetry.Credentials)
					if err != nil {
						return fmt.Errorf("invalid telemetry credentials: %w", err)
					}
					// if any specific service certificate fingerprints were provided in the config file,
					// be sure to include those when creating the http client.
					pins := []string(nil)
					if actualConfig.Telemetry.Certificates != nil {
						pins = append(pins, (*actualConfig.Telemetry.Certificates)...)
					}
					// create the HTTP client that accepts the additional server certificate fingerprints,
					// and signs requests using our identity.
					httpClient, err := remote.NewSignedClient(pins, telemetryIdentity)
					if err != nil {
						return fmt.Errorf("unable to set up telemetry HTTP client: %w", err)
					}
					opts := []otlptracehttp.Option{
						// WithEndpoint expects ONLY the host (e.g., "otelep.foo.com" or "localhost:4318")
						otlptracehttp.WithEndpoint(u.Host),
						// configure oltptrace to use our specially set up http client
						otlptracehttp.WithHTTPClient(httpClient),
					}
					if u.Scheme == "http" {
						opts = append(opts, otlptracehttp.WithInsecure())
					}
					if u.Path != "" {
						opts = append(opts, otlptracehttp.WithURLPath(u.Path))
					}

					tracerExporter, err := otlptracehttp.New(ctx, opts...)
					if err != nil {
						return fmt.Errorf("unable to set up telemetry: %w", err)
					}
					tracerExporters = append(tracerExporters, tracerExporter)
				}
			}

			// override config with env var or CLI flag, if set
			dbHost := v.GetString("server")
			if dbHost != "" && v.IsSet("server") {
				cmdConfig.dbconn.Host = dbHost
			}
			dbPort := v.GetInt("port")
			if dbPort != 0 && (v.IsSet("port") || cmdConfig.dbconn.Port == 0) {
				cmdConfig.dbconn.Port = dbPort
			}
			dbUser := v.GetString("user")
			if dbUser != "" && v.IsSet("user") {
				cmdConfig.dbconn.User = dbUser
			}
			dbPass := v.GetString("pass")
			if dbPass != "" && v.IsSet("pass") {
				cmdConfig.dbconn.Pass = dbPass
			}

			// read password from file if pass is not set and pass-file is set
			if cmdConfig.dbconn.Pass == "" {
				dbPassFile := v.GetString("pass-file")
				if dbPassFile != "" {
					passBytes, err := os.ReadFile(dbPassFile)
					if err != nil {
						return fmt.Errorf("failed to read password from file %s: %w", dbPassFile, err)
					}
					cmdConfig.dbconn.Pass = strings.TrimSpace(string(passBytes))
				}
			}

			// these are not from the config file, as they are generic credentials, used across all targets.
			// the config file uses specific ones per target
			cmdConfig.creds = credentials.Creds{
				AWS: credentials.AWSCreds{
					Endpoint:        v.GetString("aws-endpoint-url"),
					PathStyle:       v.GetBool("aws-path-style"),
					AccessKeyID:     v.GetString("aws-access-key-id"),
					SecretAccessKey: v.GetString("aws-secret-access-key"),
					Region:          v.GetString("aws-region"),
				},
				SMB: credentials.SMBCreds{
					Username: v.GetString("smb-user"),
					Password: v.GetString("smb-pass"),
					Domain:   v.GetString("smb-domain"),
				},
				SSH: credentials.SSHCreds{
					AcceptNewHostKey: v.GetBool("scp-accept-new"),
				},
			}
			cmdConfig.logger = logger

			if v.GetBool("trace-stderr") {
				exp, err := stdouttrace.New(stdouttrace.WithPrettyPrint(), stdouttrace.WithWriter(os.Stderr))
				if err != nil {
					return fmt.Errorf("failed to initialize stdouttrace exporter: %w", err)
				}
				tracerExporters = append(tracerExporters, exp)
			}
			var tracerProviderOpts []sdktrace.TracerProviderOption
			for _, exp := range tracerExporters {
				tracerProviderOpts = append(tracerProviderOpts, sdktrace.WithBatcher(exp))
			}
			otel.SetTracerProvider(sdktrace.NewTracerProvider(tracerProviderOpts...))

			return nil
		},
	}

	v = viper.New()
	v.SetEnvPrefix("db")
	v.SetEnvKeyReplacer(strings.NewReplacer("-", "_"))
	v.AutomaticEnv()

	// server hostname via CLI or env var
	pflags := cmd.PersistentFlags()
	pflags.String("server", "", "hostname for database server")

	pflags.String("config-file", "", "config file to use, if any; individual CLI flags override config file")

	// server port via CLI or env var or default
	pflags.Int("port", defaultPort, "port for database server")

	// user via CLI or env var
	pflags.String("user", "", "username for database server")

	// pass via CLI or env var
	pflags.String("pass", "", "password for database server")

	// pass-file via CLI or env var
	pflags.String("pass-file", "", "path to file containing password for database server")

	// debug via CLI or env var or default
	pflags.IntP("verbose", "v", 0, "set log level, 1 is debug, 2 is trace")
	pflags.Bool("debug", false, "set log level to debug, equivalent of --verbose=1; if both set, --verbose always overrides")
	pflags.Bool("trace-stderr", false, "trace to stderr, in addition to any configured telemetry")

	// aws options
	pflags.String("aws-endpoint-url", "", "Specify an alternative endpoint for s3 interoperable systems e.g. Digitalocean; ignored if not using s3.")
	pflags.Bool("aws-path-style", false, "Use path-style addressing of buckets instead of default virtual-host-style; ignored if not using s3.")
	pflags.String("aws-access-key-id", "", "Access Key for s3 and s3 interoperable systems; ignored if not using s3.")
	pflags.String("aws-secret-access-key", "", "Secret Access Key for s3 and s3 interoperable systems; ignored if not using s3.")
	pflags.String("aws-region", "", "Region for s3 and s3 interoperable systems; ignored if not using s3.")

	// smb options
	pflags.String("smb-user", "", "SMB username")
	pflags.String("smb-pass", "", "SMB username")
	pflags.String("smb-domain", "", "SMB domain")

	// override the DB_ for these
	if err := v.BindEnv("smb-user", "SMB_USER"); err != nil {
		return nil, err
	}
	if err := v.BindEnv("smb-pass", "SMB_PASS"); err != nil {
		return nil, err
	}
	if err := v.BindEnv("smb-domain", "SMB_DOMAIN"); err != nil {
		return nil, err
	}

	// scp options
	pflags.Bool("scp-accept-new", false, "Allow unknown SSH host keys without writing to known_hosts (still rejects mismatched keys); ignored if not using scp.")
	if err := v.BindEnv("scp-accept-new", "SCP_ACCEPT_NEW"); err != nil {
		return nil, err
	}

	for _, subCmd := range subCommands {
		if sc, err := subCmd(execs, cmdConfig); err != nil {
			return nil, err
		} else {
			cmd.AddCommand(sc)
		}
	}

	return cmd, nil
}

// Bind each cobra flag to its associated viper configuration (config file and environment variable)
func bindFlags(cmd *cobra.Command, v *viper.Viper) {
	cmd.Flags().VisitAll(func(f *pflag.Flag) {
		// Determine the naming convention of the flags when represented in the config file
		configName := f.Name
		_ = v.BindPFlag(configName, f)
		// Apply the viper config value to the flag when the flag is not set and viper has a value
		if !f.Changed && v.IsSet(configName) {
			val := v.Get(configName)
			_ = cmd.Flags().Set(f.Name, fmt.Sprintf("%v", val))
		}
	})
}

// Execute primary function for cobra
func Execute() {
	rootCmd, err := rootCmd(nil)
	if err != nil {
		log.Fatal(err)
	}
	if err := rootCmd.Execute(); err != nil {
		log.Fatal(err)
	}
}
