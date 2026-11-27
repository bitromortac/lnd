package itest

import (
	"bytes"
	"context"
	"time"

	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/btcutil/v2"
	sphinx "github.com/lightningnetwork/lightning-onion"
	"github.com/lightningnetwork/lnd/lnrpc/devrpc"
	"github.com/lightningnetwork/lnd/lntest"
	"github.com/lightningnetwork/lnd/onionmessage"
	"github.com/lightningnetwork/lnd/record"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// testBolt12OfferManagement checks that a receiver manages its offers over
// RPC. Alice lists her offers page by page, decodes them, and disables one.
// Bob then gets no invoice for the disabled offer, but still gets one for an
// offer that is enabled.
func testBolt12OfferManagement(ht *lntest.HarnessTest) {
	alice := ht.NewNode("Alice", bolt12NodeArgs(ht))
	bob := ht.NewNode("Bob", bolt12NodeArgs(ht))
	carol := ht.NewNode("Carol", bolt12NodeArgs(ht))

	ht.EnsureConnected(alice, bob)
	ht.EnsureConnected(bob, carol)
	ht.FundCoins(btcutil.SatoshiPerBitcoin, bob)
	ht.FundCoins(btcutil.SatoshiPerBitcoin, carol)

	bobAlice := ht.OpenChannel(
		bob, alice, lntest.OpenChannelParams{Amt: 500_000},
	)
	defer ht.CloseChannel(bob, bobAlice)

	// A blinded offer path starts at a peer that has a channel other than
	// the one to Alice, so Bob also has a channel with Carol.
	carolBob := ht.OpenChannel(
		carol, bob, lntest.OpenChannelParams{Amt: 500_000},
	)
	defer ht.CloseChannel(carol, carolBob)

	ht.AssertChannelInGraph(alice, bobAlice)
	ht.AssertChannelInGraph(alice, carolBob)

	const amtMsat = 50_000

	fixed := alice.RPC.CreateOffer(&devrpc.CreateOfferRequest{
		Description:  "fixed amount",
		AmountMsat:   amtMsat,
		PublicNodeId: true,
	})
	open := alice.RPC.CreateOffer(&devrpc.CreateOfferRequest{
		Description:  "payer chooses",
		PublicNodeId: true,
	})
	blinded := alice.RPC.CreateOffer(&devrpc.CreateOfferRequest{
		Description: "blinded",
	})
	created := []*devrpc.CreateOfferResponse{fixed, open, blinded}

	// The list has the offers in creation order, and all are enabled.
	list := alice.RPC.ListOffers(&devrpc.ListOffersRequest{})
	require.Len(ht, list.Offers, len(created))
	for i, offer := range list.Offers {
		require.Equal(ht, created[i].Offer, offer.Offer)
		require.Equal(ht, created[i].OfferHash, offer.OfferHash)
		require.False(ht, offer.Disabled)
		require.NotZero(ht, offer.CreationDate)
	}
	require.Equal(
		ht, list.Offers[len(created)-1].Index, list.LastIndexOffset,
	)

	// A caller pages through the list with the last index it got.
	var paged []*devrpc.Offer
	var offset uint64
	for {
		page := alice.RPC.ListOffers(&devrpc.ListOffersRequest{
			IndexOffset:  offset,
			NumMaxOffers: 2,
		})
		if len(page.Offers) == 0 {
			break
		}

		paged = append(paged, page.Offers...)
		offset = page.LastIndexOffset
	}
	require.Len(ht, paged, len(created))
	for i, offer := range paged {
		require.Equal(ht, created[i].OfferHash, offer.OfferHash)
	}

	// The public offer names Alice. The blinded offer names no node, and
	// its paths start at Bob.
	decoded := alice.RPC.DecodeOffer(&devrpc.DecodeOfferRequest{
		Offer: fixed.Offer,
	})
	require.Equal(ht, fixed.OfferHash, decoded.OfferHash)
	require.Equal(ht, "fixed amount", decoded.Description)
	require.True(ht, decoded.HasAmount)
	require.EqualValues(ht, amtMsat, decoded.AmountMsat)
	require.Equal(ht, alice.PubKey[:], decoded.OfferIssuerId)
	require.Empty(ht, decoded.OfferPaths)

	decoded = alice.RPC.DecodeOffer(&devrpc.DecodeOfferRequest{
		Offer: blinded.Offer,
	})
	require.Equal(ht, blinded.OfferHash, decoded.OfferHash)
	require.False(ht, decoded.HasAmount)
	require.Empty(ht, decoded.OfferIssuerId)
	require.NotEmpty(ht, decoded.OfferPaths)
	for _, path := range decoded.OfferPaths {
		require.Equal(ht, bob.PubKey[:], path.IntroductionNode)
	}

	// Alice disables the fixed offer. A second disable also succeeds,
	// and only the fixed offer is disabled.
	alice.RPC.DisableOffer(&devrpc.DisableOfferRequest{
		OfferHash: fixed.OfferHash,
	})
	alice.RPC.DisableOffer(&devrpc.DisableOfferRequest{
		OfferHash: fixed.OfferHash,
	})

	list = alice.RPC.ListOffers(&devrpc.ListOffersRequest{})
	require.Len(ht, list.Offers, len(created))
	for _, offer := range list.Offers {
		disabled := bytes.Equal(offer.OfferHash, fixed.OfferHash)
		require.Equal(ht, disabled, offer.Disabled)
	}

	// An unknown offer hash is not found.
	ctxt, cancel := context.WithTimeout(
		ht.Context(), lntest.DefaultTimeout,
	)
	defer cancel()

	_, err := alice.RPC.Dev.DisableOffer(
		ctxt, &devrpc.DisableOfferRequest{
			OfferHash: make([]byte, 32),
		},
	)
	require.Equal(ht, codes.NotFound, status.Code(err))

	// Bob requests an invoice for the disabled offer, and then one for
	// the open offer. Alice answers only the second request, so the first
	// reply Bob gets is the invoice for the open offer.
	alicePubKey, err := btcec.ParsePubKey(alice.PubKey[:])
	require.NoError(ht, err)

	bobPubKey, err := btcec.ParsePubKey(bob.PubKey[:])
	require.NoError(ht, err)

	replyHops := []*sphinx.HopInfo{{
		NodePub: bobPubKey,
		PlainText: onionmessage.EncodeBlindedRouteData(
			ht.T, &record.BlindedRouteData{},
		),
	}}

	bobMessages := subscribeOnionMessages(ht, bob)

	_, disabledIR, _ := buildInvoiceRequest(ht, fixed.Offer, amtMsat)
	sendInvoiceRequest(ht, alice, bob, disabledIR, replyHops)

	openIR, openIRBytes, _ := buildInvoiceRequest(ht, open.Offer, amtMsat)
	sendInvoiceRequest(ht, alice, bob, openIRBytes, replyHops)

	expectInvoiceReply(ht, bobMessages, openIR, alicePubKey)

	// No invoice for the disabled offer follows.
	select {
	case <-bobMessages:
		ht.Fatal("Alice answered a request for a disabled offer")

	case <-time.After(5 * time.Second):
	}
}
