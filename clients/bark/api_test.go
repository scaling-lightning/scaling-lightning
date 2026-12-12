package main

import (
	"context"
	"encoding/hex"
	"testing"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"

	"github.com/scaling-lightning/scaling-lightning/clients/bark/ldkrpc"
	stdlightningclient "github.com/scaling-lightning/scaling-lightning/pkg/standardclient/lightning"
	basictypes "github.com/scaling-lightning/scaling-lightning/pkg/types"
)

const peerPubkey = "02eec7245d6b7d2ccb30380bfbe2a3648cd7a942653f5aa340edcea1f283686619"

// fakeNode answers the calls of the bark client like captaind's Lightning node does. Other calls panic.
type fakeNode struct {
	ldkrpc.LightningNodeClient
	openChannel     *ldkrpc.OpenChannelRequest
	channelListings int
	paymentPolls    int
	payment         *ldkrpc.Payment
}

func (f *fakeNode) ListPeers(context.Context, *ldkrpc.ListPeersRequest,
	...grpc.CallOption) (*ldkrpc.ListPeersResponse, error) {
	return &ldkrpc.ListPeersResponse{Peers: []*ldkrpc.Peer{
		{NodeId: "03aa", Address: "elsewhere:9735"},
		{NodeId: peerPubkey, Address: "alice:9735", IsConnected: true},
	}}, nil
}

func (f *fakeNode) OpenChannel(_ context.Context, req *ldkrpc.OpenChannelRequest,
	_ ...grpc.CallOption) (*ldkrpc.OpenChannelResponse, error) {
	f.openChannel = req
	return &ldkrpc.OpenChannelResponse{UserChannelId: "42"}, nil
}

// ListChannels lists the channel without its funding transaction first, as LDK does while it's negotiated.
func (f *fakeNode) ListChannels(context.Context, *ldkrpc.ListChannelsRequest,
	...grpc.CallOption) (*ldkrpc.ListChannelsResponse, error) {
	f.channelListings++
	other := &ldkrpc.Channel{UserChannelId: "7", FundingTxo: &ldkrpc.OutPoint{Txid: "ff", Vout: 9}}
	if f.channelListings == 1 {
		return &ldkrpc.ListChannelsResponse{Channels: []*ldkrpc.Channel{other, {UserChannelId: "42"}}}, nil
	}
	return &ldkrpc.ListChannelsResponse{Channels: []*ldkrpc.Channel{other, {
		UserChannelId: "42",
		FundingTxo:    &ldkrpc.OutPoint{Txid: "0a0b0c", Vout: 1},
	}}}, nil
}

func (f *fakeNode) Bolt11Send(context.Context, *ldkrpc.Bolt11SendRequest,
	...grpc.CallOption) (*ldkrpc.Bolt11SendResponse, error) {
	return &ldkrpc.Bolt11SendResponse{PaymentId: "payment"}, nil
}

// GetPaymentDetails reports the payment pending first.
func (f *fakeNode) GetPaymentDetails(context.Context, *ldkrpc.GetPaymentDetailsRequest,
	...grpc.CallOption) (*ldkrpc.GetPaymentDetailsResponse, error) {
	f.paymentPolls++
	if f.paymentPolls == 1 {
		return &ldkrpc.GetPaymentDetailsResponse{Payment: &ldkrpc.Payment{Status: ldkrpc.PaymentStatus_PENDING}}, nil
	}
	return &ldkrpc.GetPaymentDetailsResponse{Payment: f.payment}, nil
}

func TestOpenChannelWaitsForTheFundingTransaction(t *testing.T) {
	node := &fakeNode{}
	server := &lightningServer{client: node}
	pubkey, err := basictypes.NewPubKeyFromHexString(peerPubkey)
	require.NoError(t, err)

	response, err := server.OpenChannel(context.Background(), &stdlightningclient.OpenChannelRequest{
		PubKey:       pubkey.AsBytes(),
		LocalAmtSats: 1_000_000,
	})
	require.NoError(t, err)

	require.Equal(t, peerPubkey, node.openChannel.NodePubkey)
	require.Equal(t, "alice:9735", node.openChannel.Address)
	require.Equal(t, uint64(1_000_000), node.openChannel.GetChannelAmountSats())
	require.True(t, node.openChannel.AnnounceChannel)
	require.Equal(t, 2, node.channelListings)
	require.Equal(t, []byte{0x0a, 0x0b, 0x0c}, response.FundingTxId)
	require.Equal(t, uint32(1), response.FundingTxOutputIndex)
}

func TestOpenChannelNeedsAConnectedPeer(t *testing.T) {
	server := &lightningServer{client: &fakeNode{}}
	pubkey, err := basictypes.NewPubKeyFromHexString(
		"03eec7245d6b7d2ccb30380bfbe2a3648cd7a942653f5aa340edcea1f283686619")
	require.NoError(t, err)

	_, err = server.OpenChannel(context.Background(), &stdlightningclient.OpenChannelRequest{
		PubKey:       pubkey.AsBytes(),
		LocalAmtSats: 1_000_000,
	})
	require.ErrorContains(t, err, "is not connected")
}

func TestPayInvoiceWaitsForTheOutcome(t *testing.T) {
	preimage := "0102030405060708091011121314151617181920212223242526272829303132"
	node := &fakeNode{payment: &ldkrpc.Payment{
		Status: ldkrpc.PaymentStatus_SUCCEEDED,
		Kind: &ldkrpc.PaymentKind{Kind: &ldkrpc.PaymentKind_Bolt11{
			Bolt11: &ldkrpc.Bolt11{Preimage: &preimage},
		}},
	}}
	server := &lightningServer{client: node}

	response, err := server.PayInvoice(context.Background(), &stdlightningclient.PayInvoiceRequest{Invoice: "lnbcrt1"})
	require.NoError(t, err)
	require.Equal(t, preimage, hex.EncodeToString(response.PaymentPreimage))
	require.Equal(t, 2, node.paymentPolls)
}

func TestPayInvoiceReportsAFailure(t *testing.T) {
	reason := "RouteNotFound"
	server := &lightningServer{client: &fakeNode{payment: &ldkrpc.Payment{
		Status:        ldkrpc.PaymentStatus_FAILED,
		FailureReason: &reason,
	}}}

	_, err := server.PayInvoice(context.Background(), &stdlightningclient.PayInvoiceRequest{Invoice: "lnbcrt1"})
	require.ErrorContains(t, err, "RouteNotFound")
}
