package network

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"

	"github.com/scaling-lightning/scaling-lightning/pkg/lightningnode"
)

func TestNetwork(t *testing.T) {
	assert := assert.New(t)
	mockLightningNode := NewMockLightningNodeInterface(t)
	mockBitcoinNode := NewMockBitcoinNodeInterface(t)

	mockLightningNode.On("GetName").Return("alice")
	mockLightningNode.On("SendToAddress", mock.Anything, mock.Anything, mock.Anything).Return("txid", nil)
	mockBitcoinNode.On("GetName").Return("bitcoind")
	mockBitcoinNode.On("GetNewAddress", mock.Anything).Return("address", nil)
	mockBitcoinNode.On("Generate", mock.Anything, mock.Anything, mock.Anything).Return([]string{"hash"}, nil)

	assert.Equal(mockLightningNode, mockLightningNode)

	slNetwork := &SLNetwork{}
	slNetwork.LightningNodes = []LightningNodeInterface{mockLightningNode}
	slNetwork.BitcoinNodes = []BitcoinNodeInterface{mockBitcoinNode}

	response, err := slNetwork.Send("alice", "bitcoind", 1000)
	assert.Nil(err)
	assert.Equal("txid", response)
}

func TestParseHelmfileFindsBarkNodes(t *testing.T) {
	slNetwork := &SLNetwork{helmfile: "../../examples/helmfiles/bark.yaml"}

	lightningNodes, bitcoinNodes, namespace, err := parseHelmfileForNodes(slNetwork)
	assert.Nil(t, err)
	assert.Equal(t, "sl", namespace)
	assert.Len(t, bitcoinNodes, 1)

	impls := map[string]lightningnode.NodeImpl{}
	for _, node := range lightningNodes {
		ln := node.(*lightningnode.LightningNode) //nolint:forcetypeassert
		impls[ln.Name] = ln.Impl
	}
	assert.Equal(t, map[string]lightningnode.NodeImpl{
		"bark1": lightningnode.Bark,
		"cln1":  lightningnode.CLN,
		"lnd1":  lightningnode.LND,
	}, impls)
}
