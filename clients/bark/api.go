package main

import (
	"context"
	"encoding/hex"
	"fmt"
	"time"

	"github.com/cockroachdb/errors"

	"github.com/scaling-lightning/scaling-lightning/clients/bark/ldkrpc"
	stdcommonclient "github.com/scaling-lightning/scaling-lightning/pkg/standardclient/common"
	stdlightningclient "github.com/scaling-lightning/scaling-lightning/pkg/standardclient/lightning"
	basictypes "github.com/scaling-lightning/scaling-lightning/pkg/types"
)

// How often and how long to wait for a channel's funding transaction and a payment's outcome.
const (
	pollInterval   = 500 * time.Millisecond
	fundingTimeout = time.Minute
	paymentTimeout = 2 * time.Minute
	invoiceExpiry  = 3600
)

func (s *commonServer) WalletBalance(
	ctx context.Context,
	in *stdcommonclient.WalletBalanceRequest,
) (*stdcommonclient.WalletBalanceResponse, error) {
	balances, err := s.client.GetBalances(ctx, &ldkrpc.GetBalancesRequest{})
	if err != nil {
		return nil, errors.Wrap(err, "Getting balances from captaind's Lightning gRPC")
	}
	return &stdcommonclient.WalletBalanceResponse{BalanceSats: balances.TotalOnchainBalanceSats}, nil
}

func (s *commonServer) NewAddress(
	ctx context.Context,
	in *stdcommonclient.NewAddressRequest,
) (*stdcommonclient.NewAddressResponse, error) {
	response, err := s.client.OnchainReceive(ctx, &ldkrpc.OnchainReceiveRequest{})
	if err != nil {
		return nil, errors.Wrap(err, "Getting new address from captaind's Lightning gRPC")
	}
	return &stdcommonclient.NewAddressResponse{Address: response.Address}, nil
}

func (s *lightningServer) PubKey(
	ctx context.Context,
	in *stdlightningclient.PubKeyRequest,
) (*stdlightningclient.PubKeyResponse, error) {
	response, err := s.client.GetNodeInfo(ctx, &ldkrpc.GetNodeInfoRequest{})
	if err != nil {
		return nil, errors.Wrap(err, "Getting node info from captaind's Lightning gRPC")
	}
	pubkey, err := basictypes.NewPubKeyFromHexString(response.NodeId)
	if err != nil {
		return nil, errors.Wrap(err, "Problem converting pubkey from hex")
	}
	return &stdlightningclient.PubKeyResponse{PubKey: pubkey.AsBytes()}, nil
}

func (s *lightningServer) ConnectPeer(
	ctx context.Context,
	req *stdlightningclient.ConnectPeerRequest,
) (*stdlightningclient.ConnectPeerResponse, error) {
	_, err := s.client.ConnectPeer(ctx, &ldkrpc.ConnectPeerRequest{
		NodePubkey: basictypes.NewPubKeyFromByte(req.PubKey).AsHexString(),
		Address:    fmt.Sprintf("%v:%v", req.Host, req.Port),
		// Keep the address, OpenChannel needs it.
		Persist: true,
	})
	if err != nil {
		return nil, errors.Wrap(err, "Problem connecting to peer")
	}
	return &stdlightningclient.ConnectPeerResponse{}, nil
}

// OpenChannel opens an announced channel to a connected peer, and waits until its funding transaction is known.
func (s *lightningServer) OpenChannel(
	ctx context.Context,
	req *stdlightningclient.OpenChannelRequest,
) (*stdlightningclient.OpenChannelResponse, error) {
	pubkey := basictypes.NewPubKeyFromByte(req.PubKey).AsHexString()
	address, err := s.peerAddress(ctx, pubkey)
	if err != nil {
		return nil, err
	}

	opened, err := s.client.OpenChannel(ctx, &ldkrpc.OpenChannelRequest{
		NodePubkey:      pubkey,
		Address:         address,
		Amount:          &ldkrpc.OpenChannelRequest_ChannelAmountSats{ChannelAmountSats: req.LocalAmtSats},
		AnnounceChannel: true,
	})
	if err != nil {
		return nil, errors.Wrap(err, "Problem opening channel")
	}

	ctx, cancel := context.WithTimeout(ctx, fundingTimeout)
	defer cancel()
	for {
		channels, err := s.client.ListChannels(ctx, &ldkrpc.ListChannelsRequest{})
		if err != nil {
			return nil, errors.Wrap(err, "Listing channels")
		}
		for _, channel := range channels.Channels {
			if channel.UserChannelId != opened.UserChannelId || channel.FundingTxo == nil {
				continue
			}
			txid, err := hex.DecodeString(channel.FundingTxo.Txid)
			if err != nil {
				return nil, errors.Wrap(err, "Decoding the funding txid")
			}
			return &stdlightningclient.OpenChannelResponse{
				FundingTxId:          txid,
				FundingTxOutputIndex: channel.FundingTxo.Vout,
			}, nil
		}
		if err := wait(ctx); err != nil {
			return nil, errors.Wrapf(err, "Waiting for the funding transaction of channel %v", opened.UserChannelId)
		}
	}
}

// peerAddress returns the address of a peer the node connected to.
func (s *lightningServer) peerAddress(ctx context.Context, pubkey string) (string, error) {
	peers, err := s.client.ListPeers(ctx, &ldkrpc.ListPeersRequest{})
	if err != nil {
		return "", errors.Wrap(err, "Listing peers")
	}
	for _, peer := range peers.Peers {
		if peer.NodeId == pubkey && peer.Address != "" {
			return peer.Address, nil
		}
	}
	return "", errors.Newf("Peer %v is not connected, connect to it before opening a channel", pubkey)
}

func (s *lightningServer) CreateInvoice(
	ctx context.Context,
	req *stdlightningclient.CreateInvoiceRequest,
) (*stdlightningclient.CreateInvoiceResponse, error) {
	amountMsat := req.AmtSats * 1000
	response, err := s.client.Bolt11Receive(ctx, &ldkrpc.Bolt11ReceiveRequest{
		AmountMsat: &amountMsat,
		Description: &ldkrpc.Bolt11InvoiceDescription{
			Kind: &ldkrpc.Bolt11InvoiceDescription_Direct{Direct: "scaling lightning"},
		},
		ExpirySecs: invoiceExpiry,
	})
	if err != nil {
		return nil, errors.Wrap(err, "Creating invoice via captaind's Lightning gRPC")
	}
	return &stdlightningclient.CreateInvoiceResponse{Invoice: response.Invoice}, nil
}

// PayInvoice pays an invoice and waits for the outcome.
func (s *lightningServer) PayInvoice(
	ctx context.Context,
	req *stdlightningclient.PayInvoiceRequest,
) (*stdlightningclient.PayInvoiceResponse, error) {
	sent, err := s.client.Bolt11Send(ctx, &ldkrpc.Bolt11SendRequest{Invoice: req.Invoice})
	if err != nil {
		return nil, errors.Wrap(err, "Paying invoice via captaind's Lightning gRPC")
	}

	ctx, cancel := context.WithTimeout(ctx, paymentTimeout)
	defer cancel()
	for {
		details, err := s.client.GetPaymentDetails(ctx, &ldkrpc.GetPaymentDetailsRequest{PaymentId: sent.PaymentId})
		if err != nil {
			return nil, errors.Wrap(err, "Getting payment details")
		}
		payment := details.GetPayment()
		switch payment.GetStatus() {
		case ldkrpc.PaymentStatus_SUCCEEDED:
			preimage, err := hex.DecodeString(payment.GetKind().GetBolt11().GetPreimage())
			if err != nil {
				return nil, errors.Wrap(err, "Decoding the payment preimage")
			}
			return &stdlightningclient.PayInvoiceResponse{PaymentPreimage: preimage}, nil
		case ldkrpc.PaymentStatus_FAILED:
			return nil, errors.Newf("Payment failed: %v", payment.GetFailureReason())
		case ldkrpc.PaymentStatus_PENDING:
		}
		if err := wait(ctx); err != nil {
			return nil, errors.Wrapf(err, "Waiting for payment %v", sent.PaymentId)
		}
	}
}

func (s *lightningServer) ChannelBalance(
	ctx context.Context,
	req *stdlightningclient.ChannelBalanceRequest,
) (*stdlightningclient.ChannelBalanceResponse, error) {
	balances, err := s.client.GetBalances(ctx, &ldkrpc.GetBalancesRequest{})
	if err != nil {
		return nil, errors.Wrap(err, "Getting balances from captaind's Lightning gRPC")
	}
	return &stdlightningclient.ChannelBalanceResponse{BalanceSats: balances.TotalLightningBalanceSats}, nil
}

// wait waits one poll interval, or until ctx is done.
func wait(ctx context.Context) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(pollInterval):
		return nil
	}
}
