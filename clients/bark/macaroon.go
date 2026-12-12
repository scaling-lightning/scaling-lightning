package main

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"strings"
	"time"

	"github.com/cockroachdb/errors"
	"google.golang.org/grpc"
	"google.golang.org/grpc/mem"
	"google.golang.org/grpc/metadata"
	"google.golang.org/protobuf/proto"
	"gopkg.in/macaroon.v2"
)

// LDK Server and captaind take a macaroon in the "macaroon" header. Each request carries its own copy, with a last
// caveat that binds it to the RPC method, the exact gRPC body and the current time. The server refuses the request
// when the body differs or the time is off by more than a minute. See bind_macaroon_to_request in ldk-server's
// ldk-server-macaroons crate.
const (
	macaroonHeader        = "macaroon"
	requestCaveatPrefix   = "request = "
	grpcFrameHeaderLength = 5
)

// macaroonAuth signs every request with a request-bound copy of a macaroon.
type macaroonAuth struct {
	macaroon *macaroon.Macaroon
	now      func() time.Time
}

// newMacaroonAuth reads a hex encoded v2 macaroon, as LDK Server and captaind write to admin.macaroon.
func newMacaroonAuth(token string) (*macaroonAuth, error) {
	raw, err := hex.DecodeString(strings.TrimSpace(token))
	if err != nil {
		return nil, errors.Wrap(err, "the macaroon is not hex encoded")
	}
	var m macaroon.Macaroon
	if err := m.UnmarshalBinary(raw); err != nil {
		return nil, errors.Wrap(err, "reading the macaroon")
	}
	caveats := m.Caveats()
	if len(caveats) > 0 && strings.HasPrefix(string(caveats[len(caveats)-1].Id), requestCaveatPrefix) {
		return nil, errors.New("the macaroon is bound to a single request, use the admin.macaroon file")
	}
	return &macaroonAuth{macaroon: &m, now: time.Now}, nil
}

// bind returns the hex encoded macaroon for one request of method, whose framed gRPC body is body.
func (a *macaroonAuth) bind(method string, body []byte) (string, error) {
	digest := sha256.Sum256(body)
	caveat := fmt.Sprintf("%s%d %s %x", requestCaveatPrefix, a.now().Unix(), method, digest)
	m := a.macaroon.Clone()
	if err := m.AddFirstPartyCaveat([]byte(caveat)); err != nil {
		return "", errors.Wrap(err, "binding the macaroon to the request")
	}
	raw, err := m.MarshalBinary()
	if err != nil {
		return "", errors.Wrap(err, "encoding the macaroon")
	}
	return hex.EncodeToString(raw), nil
}

// unaryInterceptor encodes the request itself, so the macaroon is bound to the exact bytes gRPC sends.
func (a *macaroonAuth) unaryInterceptor(ctx context.Context, method string, req, reply any, cc *grpc.ClientConn,
	invoker grpc.UnaryInvoker, opts ...grpc.CallOption) error {
	body, err := encodeRequest(req)
	if err != nil {
		return err
	}
	ctx, err = a.withMacaroon(ctx, method, frame(body))
	if err != nil {
		return err
	}
	return invoker(ctx, method, encodedRequest(body), reply, cc, append(opts, grpc.ForceCodecV2(requestCodec{}))...)
}

// streamInterceptor binds a request stream to an empty body, as the server can't wait for its end. A single request
// is bound when it's sent, and the stream only opens then.
func (a *macaroonAuth) streamInterceptor(ctx context.Context, desc *grpc.StreamDesc, cc *grpc.ClientConn,
	method string, streamer grpc.Streamer, opts ...grpc.CallOption) (grpc.ClientStream, error) {
	if desc.ClientStreams {
		ctx, err := a.withMacaroon(ctx, method, nil)
		if err != nil {
			return nil, err
		}
		return streamer(ctx, desc, cc, method, opts...)
	}
	return &boundStream{auth: a, ctx: ctx, desc: desc, cc: cc, method: method, streamer: streamer, opts: opts}, nil
}

func (a *macaroonAuth) withMacaroon(ctx context.Context, fullMethod string, body []byte) (context.Context, error) {
	token, err := a.bind(fullMethod[strings.LastIndex(fullMethod, "/")+1:], body)
	if err != nil {
		return ctx, err
	}
	return metadata.AppendToOutgoingContext(ctx, macaroonHeader, token), nil
}

// boundStream opens a server stream once its request is known.
type boundStream struct {
	grpc.ClientStream
	auth     *macaroonAuth
	ctx      context.Context //nolint:containedctx // the stream opens with it on the first SendMsg
	desc     *grpc.StreamDesc
	cc       *grpc.ClientConn
	method   string
	streamer grpc.Streamer
	opts     []grpc.CallOption
}

func (s *boundStream) SendMsg(m any) error {
	if s.ClientStream != nil {
		return errors.New("the request of a server stream is sent once")
	}
	body, err := encodeRequest(m)
	if err != nil {
		return err
	}
	ctx, err := s.auth.withMacaroon(s.ctx, s.method, frame(body))
	if err != nil {
		return err
	}
	stream, err := s.streamer(ctx, s.desc, s.cc, s.method, append(s.opts, grpc.ForceCodecV2(requestCodec{}))...)
	if err != nil {
		return err //nolint:wrapcheck // a gRPC status, keep it unwrapped
	}
	s.ClientStream = stream
	return stream.SendMsg(encodedRequest(body)) //nolint:wrapcheck // a gRPC status, keep it unwrapped
}

func (s *boundStream) Context() context.Context {
	if s.ClientStream == nil {
		return s.ctx
	}
	return s.ClientStream.Context()
}

func (s *boundStream) CloseSend() error {
	if s.ClientStream == nil {
		return errors.New("the stream has no request")
	}
	return s.ClientStream.CloseSend() //nolint:wrapcheck // a gRPC status, keep it unwrapped
}

func (s *boundStream) RecvMsg(m any) error {
	if s.ClientStream == nil {
		return errors.New("the stream has no request")
	}
	return s.ClientStream.RecvMsg(m) //nolint:wrapcheck // a gRPC status, keep it unwrapped
}

func (s *boundStream) Header() (metadata.MD, error) {
	if s.ClientStream == nil {
		return nil, errors.New("the stream has no request")
	}
	return s.ClientStream.Header() //nolint:wrapcheck // a gRPC status, keep it unwrapped
}

func (s *boundStream) Trailer() metadata.MD {
	if s.ClientStream == nil {
		return nil
	}
	return s.ClientStream.Trailer()
}

// encodedRequest is a request that was already encoded, and is sent as is.
type encodedRequest []byte

// requestCodec sends encoded requests as they are, and decodes replies with protobuf.
type requestCodec struct{}

func (requestCodec) Marshal(v any) (mem.BufferSlice, error) {
	if body, ok := v.(encodedRequest); ok {
		return mem.BufferSlice{mem.SliceBuffer(body)}, nil
	}
	body, err := encodeRequest(v)
	if err != nil {
		return nil, err
	}
	return mem.BufferSlice{mem.SliceBuffer(body)}, nil
}

func (requestCodec) Unmarshal(data mem.BufferSlice, v any) error {
	m, ok := v.(proto.Message)
	if !ok {
		return errors.Errorf("can't decode %T, it's not a protobuf message", v)
	}
	buf := data.MaterializeToBuffer(mem.DefaultBufferPool())
	defer buf.Free()
	return errors.Wrap(proto.Unmarshal(buf.ReadOnlyData(), m), "decoding the reply")
}

func (requestCodec) Name() string {
	return "proto"
}

func encodeRequest(v any) ([]byte, error) {
	m, ok := v.(proto.Message)
	if !ok {
		return nil, errors.Errorf("can't encode %T, it's not a protobuf message", v)
	}
	body, err := proto.Marshal(m)
	return body, errors.Wrap(err, "encoding the request")
}

// frame adds the gRPC message header: no compression and the length.
func frame(body []byte) []byte {
	framed := make([]byte, grpcFrameHeaderLength+len(body))
	binary.BigEndian.PutUint32(framed[1:grpcFrameHeaderLength], uint32(len(body))) //nolint:gosec
	copy(framed[grpcFrameHeaderLength:], body)
	return framed
}
