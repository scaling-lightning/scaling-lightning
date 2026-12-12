package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/mem"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/test/bufconn"
	"google.golang.org/protobuf/proto"
	"gopkg.in/macaroon.v2"

	ldkproto "github.com/scaling-lightning/scaling-lightning/clients/bark/ldkrpc"
)

// From ldk-server-macaroons/tests/data/macaroons-v2.txt: a credential limited to node:read, and its request proof
// for GetNodeInfo with the empty gRPC frame at 1800000000.
const (
	referenceRootKey    = "test-key"
	referenceCredential = "0201000207746573742d69640002177065726d697373696f6e73203d206e6f64653a7265616400000620fcd6db26ff34eca91e70ec1822ebb0e5ebb0ba3968cdb6544b900d9142a57659"                                                                                                                                                                                                         //nolint:lll
	referenceProof      = "0201000207746573742d69640002177065726d697373696f6e73203d206e6f64653a7265616400026172657175657374203d2031383030303030303030204765744e6f6465496e666f2038383535353038616164653136656335373364323165366134383564666430613736323430383563316131346235656364643634383564653063363833396134000006206553a4b4f42f654b01b195823008752c41d0cff8247b77fbb77e4860debcc7e2" //nolint:lll
)

func TestBindMatchesLdkServer(t *testing.T) {
	auth, err := newMacaroonAuth(referenceCredential + "\n")
	require.NoError(t, err)
	auth.now = func() time.Time { return time.Unix(1800000000, 0) }

	proof, err := auth.bind("GetNodeInfo", frame(nil))
	require.NoError(t, err)
	// The same token and signature. The reference writes the empty location field (0100), which the Go encoder
	// leaves out and LDK Server reads as optional.
	require.Equal(t, "02"+strings.TrimPrefix(referenceProof, "020100"), proof)
}

func TestNewMacaroonAuthRefusesBadTokens(t *testing.T) {
	_, err := newMacaroonAuth("not hex")
	require.Error(t, err)

	_, err = newMacaroonAuth(referenceProof)
	require.ErrorContains(t, err, "single request")
}

// capturedRequest is what the test server received: the macaroon header and the framed body.
type capturedRequest struct {
	method   string
	macaroon string
	body     []byte
}

// rawCodec hands the server the request bytes as they arrived.
type rawCodec struct{}

func (rawCodec) Marshal(v any) (mem.BufferSlice, error) {
	b, err := proto.Marshal(v.(proto.Message))      //nolint:forcetypeassert
	return mem.BufferSlice{mem.SliceBuffer(b)}, err //nolint:wrapcheck
}

func (rawCodec) Unmarshal(data mem.BufferSlice, v any) error {
	*(v.(*[]byte)) = data.Materialize() //nolint:forcetypeassert
	return nil
}

func (rawCodec) Name() string { return "proto" }

func startCapturingServer(t *testing.T) (*grpc.ClientConn, chan capturedRequest) {
	t.Helper()
	captured := make(chan capturedRequest, 10)
	listener := bufconn.Listen(1 << 20)
	server := grpc.NewServer(
		grpc.ForceServerCodecV2(rawCodec{}),
		grpc.UnknownServiceHandler(func(_ any, stream grpc.ServerStream) error {
			method, _ := grpc.MethodFromServerStream(stream)
			md, _ := metadata.FromIncomingContext(stream.Context())
			request := capturedRequest{method: method, macaroon: strings.Join(md.Get(macaroonHeader), ",")}
			if !strings.HasSuffix(method, "/SubscribeChanges") {
				var body []byte
				if err := stream.RecvMsg(&body); err != nil {
					return err //nolint:wrapcheck
				}
				request.body = frame(body)
			}
			captured <- request
			return stream.SendMsg(&ldkproto.GetNodeInfoResponse{})
		}),
	)
	go server.Serve(listener) //nolint:errcheck
	t.Cleanup(server.Stop)

	auth, err := newMacaroonAuth(referenceCredential)
	require.NoError(t, err)
	conn, err := grpc.NewClient("passthrough:///bufnet",
		grpc.WithContextDialer(func(context.Context, string) (net.Conn, error) { return listener.Dial() }),
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithUnaryInterceptor(auth.unaryInterceptor),
		grpc.WithStreamInterceptor(auth.streamInterceptor),
	)
	require.NoError(t, err)
	t.Cleanup(func() { conn.Close() }) //nolint:errcheck
	return conn, captured
}

// requireBound checks the macaroon like LDK Server does: signed by the root key, and its last caveat binds the method
// and the body that arrived.
func requireBound(t *testing.T, request capturedRequest, method string) {
	t.Helper()
	raw, err := hex.DecodeString(request.macaroon)
	require.NoError(t, err)
	var m macaroon.Macaroon
	require.NoError(t, m.UnmarshalBinary(raw))
	require.NoError(t, m.Verify([]byte(referenceRootKey), func(string) error { return nil }, nil))

	caveats := m.Caveats()
	require.Equal(t, "permissions = node:read", string(caveats[0].Id))
	var timestamp int64
	var boundMethod, digest string
	_, err = fmt.Sscanf(string(caveats[len(caveats)-1].Id), "request = %d %s %s", &timestamp, &boundMethod, &digest)
	require.NoError(t, err)
	require.Equal(t, method, boundMethod)
	require.InDelta(t, time.Now().Unix(), timestamp, 5)
	require.Equal(t, fmt.Sprintf("%x", sha256.Sum256(request.body)), digest)
}

func TestMacaroonIsBoundToEachRequest(t *testing.T) {
	conn, captured := startCapturingServer(t)
	client := ldkproto.NewLightningNodeClient(conn)
	ctx := context.Background()

	t.Run("unary", func(t *testing.T) {
		_, err := client.GetNodeInfo(ctx, &ldkproto.GetNodeInfoRequest{})
		require.NoError(t, err)
		requireBound(t, <-captured, "GetNodeInfo")

		_, err = client.ListPayments(ctx, &ldkproto.ListPaymentsRequest{})
		require.NoError(t, err)
		requireBound(t, <-captured, "ListPayments")
	})

	t.Run("server stream", func(t *testing.T) {
		stream, err := client.SubscribeEvents(ctx, &ldkproto.SubscribeEventsRequest{})
		require.NoError(t, err)
		request := <-captured
		require.Equal(t, "/api.LightningNode/SubscribeEvents", request.method)
		requireBound(t, request, "SubscribeEvents")
		_, _ = stream.Recv()
	})

	t.Run("request stream binds an empty body", func(t *testing.T) {
		stream, err := client.SubscribeChanges(ctx)
		require.NoError(t, err)
		request := <-captured
		request.body = nil
		requireBound(t, request, "SubscribeChanges")
		_ = stream.CloseSend()
	})
}
