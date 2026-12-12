package main

import (
	"context"
	"crypto/x509"
	"flag"
	"fmt"
	"net"
	"os"
	"time"

	"github.com/cockroachdb/errors"
	"github.com/rs/zerolog/log"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"

	"github.com/scaling-lightning/scaling-lightning/clients/bark/ldkrpc"
	stdcommonclient "github.com/scaling-lightning/scaling-lightning/pkg/standardclient/common"
	stdlightningclient "github.com/scaling-lightning/scaling-lightning/pkg/standardclient/lightning"
	"github.com/scaling-lightning/scaling-lightning/pkg/tools"
)

// The bark client serves scaling lightning's standard API for captaind, the Ark server of bark. captaind runs a
// Lightning node on LDK and serves ldk-server's gRPC API for it, over TLS with request-bound macaroons.

type appConfig struct {
	tlsFilePath      string
	macaroonFilePath string
	grpcAddress      string
	grpcPort         int
	apiPort          int
}

func main() {
	var helpRequested = errors.New("Help requested")

	appConfig := appConfig{}

	err := parseFlags(&appConfig, helpRequested)
	if err != nil {
		if errors.Is(err, helpRequested) {
			flag.Usage()
			return
		}
		log.Fatal().Err(err).Msg("Problem parsing flags")
	}

	var client ldkrpc.LightningNodeClient

	// captaind writes the certificate and macaroon once its Lightning node is up.
	err = tools.Retry(func(cancel context.CancelFunc) error {
		conn, err := connect(appConfig)
		if err != nil {
			log.Warn().Err(err).Msg("Problem when connecting to captaind's Lightning gRPC, perhaps it's not ready")
			return err
		}
		c := ldkrpc.NewLightningNodeClient(conn)
		if _, err := c.GetNodeInfo(context.Background(), &ldkrpc.GetNodeInfoRequest{}); err != nil {
			conn.Close() //nolint:errcheck
			log.Warn().Err(err).Msg("captaind's Lightning node is not ready")
			return errors.Wrap(err, "Getting node info")
		}
		client = c
		return nil
	}, 15*time.Second, 10*time.Minute)
	if err != nil {
		log.Fatal().Err(err).Msg("Starting bark client")
	}

	log.Info().Msg("Waiting for command")

	err = startGRPCServer(appConfig.apiPort, client)
	if err != nil {
		log.Fatal().Err(err).Msg("Starting gRPC api server")
	}
}

func connect(appConfig appConfig) (*grpc.ClientConn, error) {
	tlsCert, err := os.ReadFile(appConfig.tlsFilePath)
	if err != nil {
		return nil, errors.Wrap(err, "Reading captaind's TLS certificate")
	}
	certPool := x509.NewCertPool()
	if !certPool.AppendCertsFromPEM(tlsCert) {
		return nil, errors.New("captaind's TLS certificate is not PEM encoded")
	}
	macaroon, err := os.ReadFile(appConfig.macaroonFilePath)
	if err != nil {
		return nil, errors.Wrap(err, "Reading captaind's macaroon")
	}
	auth, err := newMacaroonAuth(string(macaroon))
	if err != nil {
		return nil, err
	}

	conn, err := grpc.NewClient(
		fmt.Sprintf("%s:%d", appConfig.grpcAddress, appConfig.grpcPort),
		// The chart adds the node's name to the certificate's hosts.
		grpc.WithTransportCredentials(credentials.NewClientTLSFromCert(certPool, "")),
		grpc.WithUnaryInterceptor(auth.unaryInterceptor),
		grpc.WithStreamInterceptor(auth.streamInterceptor),
	)
	return conn, errors.Wrap(err, "Connecting to captaind's Lightning gRPC")
}

type lightningServer struct {
	stdlightningclient.UnimplementedLightningServer
	client ldkrpc.LightningNodeClient
}

type commonServer struct {
	stdcommonclient.UnimplementedCommonServer
	client ldkrpc.LightningNodeClient
}

func startGRPCServer(port int, client ldkrpc.LightningNodeClient) error {
	lis, err := net.Listen("tcp", fmt.Sprintf(":%d", port))
	if err != nil {
		return errors.Wrapf(err, "Listening on port %d", port)
	}
	s := grpc.NewServer()
	stdcommonclient.RegisterCommonServer(s, &commonServer{client: client})
	stdlightningclient.RegisterLightningServer(s, &lightningServer{client: client})

	log.Info().Msgf("Starting gRPC server on port %d", port)
	if err := s.Serve(lis); err != nil {
		return errors.Wrap(err, "Serving gRPC server")
	}
	return nil
}

func parseFlags(appConfig *appConfig, helpRequested error) error {
	var help = flag.Bool("help", false, "Show help")

	flag.StringVar(&appConfig.tlsFilePath, "tlsfilepath", "", "File location of captaind's Lightning tls.crt")
	flag.StringVar(&appConfig.macaroonFilePath, "macaroonfilepath", "",
		"File location of captaind's Lightning admin.macaroon")
	flag.StringVar(&appConfig.grpcAddress, "grpcaddress", "", "captaind's Lightning gRPC address")
	flag.IntVar(&appConfig.grpcPort, "grpcport", 3540, "Optional: captaind's Lightning gRPC port")
	flag.IntVar(&appConfig.apiPort, "apiport", 8181, "Optional: Port to run gRPC API on")

	flag.Parse()

	if *help {
		return helpRequested
	}

	return validateFlags(appConfig)
}

func validateFlags(appConfig *appConfig) error {
	if appConfig.tlsFilePath == "" {
		return errors.New("TLS file path required. Please use the -tlsfilepath flag")
	}
	if appConfig.macaroonFilePath == "" {
		return errors.New("Macaroon file path required. Please use the -macaroonfilepath flag")
	}
	if appConfig.grpcAddress == "" {
		return errors.New("gRPC address required. Please use the -grpcaddress flag")
	}
	return nil
}
