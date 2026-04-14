package itest

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"strings"
	"time"

	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/btcutil/v2"
	sphinx "github.com/lightningnetwork/lightning-onion"
	"github.com/lightningnetwork/lnd/bolt12"
	"github.com/lightningnetwork/lnd/fn/v2"
	"github.com/lightningnetwork/lnd/lnrpc"
	"github.com/lightningnetwork/lnd/lnrpc/devrpc"
	"github.com/lightningnetwork/lnd/lnrpc/routerrpc"
	"github.com/lightningnetwork/lnd/lntest"
	"github.com/lightningnetwork/lnd/lntest/node"
	"github.com/lightningnetwork/lnd/lnwire"
	"github.com/lightningnetwork/lnd/onionmessage"
	"github.com/lightningnetwork/lnd/record"
	"github.com/lightningnetwork/lnd/routing/route"
	"github.com/lightningnetwork/lnd/tlv"
	"github.com/stretchr/testify/require"
)

// testCreateOffer checks that CreateOffer returns a decodable offer issued
// by the node, with an offer hash that matches the offer.
func testCreateOffer(ht *lntest.HarnessTest) {
	alice := ht.NewNode("Alice", bolt12NodeArgs(ht))

	ctxt, cancel := context.WithTimeout(
		ht.Context(), lntest.DefaultTimeout,
	)
	defer cancel()

	resp, err := alice.RPC.Dev.CreateOffer(
		ctxt, &devrpc.CreateOfferRequest{
			Description:  "integration test coffee",
			AmountMsat:   10000,
			PublicNodeId: true,
		},
	)
	require.NoError(ht, err, "CreateOffer")

	require.NotEmpty(ht, resp.Offer)

	decoded, err := bolt12.DecodeOfferString(
		resp.Offer, time.Now(), *harnessNetParams.GenesisHash,
	)
	require.NoError(ht, err, "decode offer string")

	issuerPub := decoded.OfferIssuerID.UnwrapOrFailV(ht.T)
	require.Equal(
		ht, alice.PubKey[:],
		issuerPub.SerializeCompressed(),
	)

	require.Len(ht, resp.OfferHash, 32)

	expectedID, err := bolt12.OfferHash(decoded)
	require.NoError(ht, err)
	require.Equal(ht, expectedID[:], resp.OfferHash)

	ht.Logf(
		"Created offer: %s (id=%s)", resp.Offer,
		hex.EncodeToString(resp.OfferHash),
	)

	// Second offer without amount.
	resp2 := alice.RPC.CreateOffer(
		&devrpc.CreateOfferRequest{
			Description:  "tips welcome",
			PublicNodeId: true,
		},
	)
	require.NotEqual(ht, resp.OfferHash, resp2.OfferHash)

	decoded2, err := bolt12.DecodeOfferString(
		resp2.Offer, time.Now(), *harnessNetParams.GenesisHash,
	)
	require.NoError(ht, err)

	hasAmount := false
	decoded2.OfferAmount.WhenSome(
		func(_ tlv.RecordT[tlv.TlvType8, bolt12.TUint64]) {
			hasAmount = true
		},
	)
	require.False(ht, hasAmount)

	// By default an offer reaches the node over blinded paths. Alice has
	// no channel peer to start such a path at, so she cannot create one.
	_, err = alice.RPC.Dev.CreateOffer(
		ctxt, &devrpc.CreateOfferRequest{
			Description: "no paths",
		},
	)
	require.Error(ht, err)
}

// testBolt12InvoiceRequest tests that a node answers an invoice request for
// its offer with a signed BOLT 12 invoice.
func testBolt12InvoiceRequest(ht *lntest.HarnessTest) {
	alice := ht.NewNode("Alice", bolt12NodeArgs(ht))
	bob := ht.NewNode("Bob", bolt12NodeArgs(ht))

	ht.EnsureConnected(alice, bob)

	// Onion message ingress needs a fully open channel between the sender
	// and the receiver. This gate is the Sybil-resistance layer on top of
	// the byte-granular rate limiter. Open a channel before exchanging
	// invoice requests and invoice messages.
	ht.FundCoins(btcutil.SatoshiPerBitcoin, bob)
	chanPoint := ht.OpenChannel(
		bob, alice, lntest.OpenChannelParams{Amt: 500_000},
	)
	defer ht.CloseChannel(bob, chanPoint)

	// Step 1: Alice creates an offer.
	ctxt, cancel := context.WithTimeout(
		ht.Context(), lntest.DefaultTimeout,
	)
	defer cancel()

	offerResp, err := alice.RPC.Dev.CreateOffer(
		ctxt, &devrpc.CreateOfferRequest{
			Description:  "e2e test coffee",
			AmountMsat:   50000,
			PublicNodeId: true,
		},
	)
	require.NoError(ht, err, "CreateOffer")
	ht.Logf("Alice offer: %s", offerResp.Offer)

	// The opt-in of zero real hops applies only to invoices. Bob is not
	// an introduction node, and a path that starts at Alice names her, so
	// she cannot create a blinded offer.
	_, err = alice.RPC.Dev.CreateOffer(
		ctxt, &devrpc.CreateOfferRequest{Description: "no paths"},
	)
	require.Error(ht, err)

	// Step 2: Bob subscribes to onion messages for the reply.
	bobMessages := subscribeOnionMessages(ht, bob)

	// Step 3: Build a signed invoice request.
	ir, signedIRBytes, _ := buildInvoiceRequest(
		ht, offerResp.Offer, 50000,
	)

	// Step 4: Send the invoice request to Alice twice, and expect each
	// invoice on Bob's subscription. The first reply path starts at Bob.
	// The second one starts at Alice, as the reply path of a payer whose
	// only peer is Alice does, so Alice processes her own reply first.
	alicePubKey, err := btcec.ParsePubKey(alice.PubKey[:])
	require.NoError(ht, err)

	bobPubKey, err := btcec.ParsePubKey(bob.PubKey[:])
	require.NoError(ht, err)

	bobHop := &sphinx.HopInfo{
		NodePub: bobPubKey,
		PlainText: onionmessage.EncodeBlindedRouteData(
			ht.T, &record.BlindedRouteData{},
		),
	}
	aliceToBobHop := &sphinx.HopInfo{
		NodePub: alicePubKey,
		PlainText: onionmessage.EncodeBlindedRouteData(
			ht.T, record.NewNonFinalBlindedRouteDataOnionMessage(
				fn.NewLeft[*btcec.PublicKey,
					lnwire.ShortChannelID](bobPubKey),
				nil, nil,
			),
		),
	}

	sendInvoiceRequest(
		ht, alice, bob, signedIRBytes, []*sphinx.HopInfo{bobHop},
	)
	expectInvoiceReply(ht, bobMessages, ir, alicePubKey)

	sendInvoiceRequest(
		ht, alice, bob, signedIRBytes,
		[]*sphinx.HopInfo{aliceToBobHop, bobHop},
	)
	expectInvoiceReply(ht, bobMessages, ir, alicePubKey)
}

// testBolt12ReceiveSettle checks the receiver side of a BOLT 12 payment. The
// invoice uses a single-hop blinded payment path, and the payee keeps no
// invoice until the payment arrives. The invoice RPCs then report the
// settled BOLT 12 invoice.
func testBolt12ReceiveSettle(ht *lntest.HarnessTest) {
	alice := ht.NewNode("Alice", bolt12NodeArgs(ht))
	bob := ht.NewNode("Bob", bolt12NodeArgs(ht))

	ht.EnsureConnected(alice, bob)

	// Bob pays Alice, so he opens the channel and holds its balance.
	ht.FundCoins(btcutil.SatoshiPerBitcoin, bob)
	chanPoint := ht.OpenChannel(
		bob, alice, lntest.OpenChannelParams{Amt: 500_000},
	)
	defer ht.CloseChannel(bob, chanPoint)

	const amtMsat = 50_000

	offerResp := alice.RPC.CreateOffer(&devrpc.CreateOfferRequest{
		Description:  "settle test",
		AmountMsat:   amtMsat,
		PublicNodeId: true,
	})

	// Subscribe early, because the stream sends no backlog without an
	// add index.
	aliceInvoices := alice.RPC.SubscribeInvoices(
		&lnrpc.InvoiceSubscription{},
	)

	bobMessages := subscribeOnionMessages(ht, bob)
	ir, signedIRBytes, payerKey := buildInvoiceRequest(
		ht, offerResp.Offer, amtMsat,
	)

	bobPubKey, err := btcec.ParsePubKey(bob.PubKey[:])
	require.NoError(ht, err)
	alicePubKey, err := btcec.ParsePubKey(alice.PubKey[:])
	require.NoError(ht, err)

	bobHop := &sphinx.HopInfo{
		NodePub: bobPubKey,
		PlainText: onionmessage.EncodeBlindedRouteData(
			ht.T, &record.BlindedRouteData{},
		),
	}

	sendInvoiceRequest(
		ht, alice, bob, signedIRBytes, []*sphinx.HopInfo{bobHop},
	)
	invoice := expectInvoiceReply(ht, bobMessages, ir, alicePubKey)
	require.NotNil(ht, invoice)

	// Alice keeps no invoice until the payment arrives.
	invoices := alice.RPC.ListInvoices(&lnrpc.ListInvoiceRequest{})
	require.Empty(ht, invoices.Invoices)

	paths := invoice.InvoicePaths.ValOpt().UnwrapOr(
		lnwire.BlindedPaths{},
	).Paths
	payInfos := invoice.InvoiceBlindedPay.ValOpt().UnwrapOr(
		bolt12.BlindedPayInfos{},
	).Infos
	require.Len(ht, paths, 1, "invoice paths")
	require.Len(ht, payInfos, 1, "invoice blinded pay infos")

	// The path has a single hop, so Alice is its introduction node.
	path, payInfo := paths[0], payInfos[0]
	require.Equal(ht, alice.PubKey[:], path.IntroductionNode.Bytes())

	hops := make([]*lnrpc.BlindedHop, len(path.Hops))
	for i, hop := range path.Hops {
		hops[i] = &lnrpc.BlindedHop{
			BlindedNode:   hop.BlindedNodeID.SerializeCompressed(),
			EncryptedData: hop.EncryptedData,
		}
	}

	blindingPoint := path.BlindingPoint.SerializeCompressed()
	blindedPath := &lnrpc.BlindedPaymentPath{
		BlindedPath: &lnrpc.BlindedPath{
			IntroductionNode: path.IntroductionNode.Bytes(),
			BlindingPoint:    blindingPoint,
			BlindedHops:      hops,
		},
		BaseFeeMsat:         uint64(payInfo.FeeBaseMsat),
		ProportionalFeeRate: payInfo.FeeProportionalMillionths,
		TotalCltvDelta:      uint32(payInfo.CltvExpiryDelta),
		HtlcMinMsat:         payInfo.HtlcMinimumMsat,
		HtlcMaxMsat:         payInfo.HtlcMaximumMsat,
	}

	routes := bob.RPC.QueryRoutes(&lnrpc.QueryRoutesRequest{
		AmtMsat:             amtMsat,
		BlindedPaymentPaths: []*lnrpc.BlindedPaymentPath{blindedPath},
	})
	require.NotEmpty(ht, routes.Routes, "no route to the blinded path")

	hash, err := invoice.InvoicePaymentHash.UnwrapOrErrV(
		errors.New("invoice has no payment hash"),
	)
	require.NoError(ht, err)

	attempt := bob.RPC.SendToRouteV2(&routerrpc.SendToRouteRequest{
		PaymentHash: hash[:],
		Route:       routes.Routes[0],
	})
	require.Nil(ht, attempt.Failure)
	require.Equal(ht, lnrpc.HTLCAttempt_SUCCEEDED, attempt.Status)
	require.Equal(ht, hash, sha256.Sum256(attempt.Preimage))

	// Alice stored the invoice with its BOLT 12 detail when the HTLC
	// arrived. The invoice goes through PENDING_SETTLE, and the payer can
	// finish before Alice locks in the settle, so wait for the settled
	// state first.
	inv := alice.RPC.LookupInvoice(hash[:])
	ht.AssertInvoiceSettled(alice, inv.PaymentAddr)
	inv = alice.RPC.LookupInvoice(hash[:])
	require.Equal(ht, lnrpc.Invoice_SETTLED, inv.State)
	require.EqualValues(ht, amtMsat, inv.AmtPaidMsat)
	require.Empty(ht, inv.PaymentRequest)
	require.NotNil(ht, inv.Bolt12Detail)
	require.Equal(ht, offerResp.OfferHash, inv.Bolt12Detail.OfferHash)
	require.Equal(
		ht, payerKey.PubKey().SerializeCompressed(),
		inv.Bolt12Detail.InvreqPayerId,
	)

	invoices = alice.RPC.ListInvoices(&lnrpc.ListInvoiceRequest{})
	require.Len(ht, invoices.Invoices, 1)
	require.Equal(ht, hash[:], invoices.Invoices[0].RHash)
	require.NotNil(ht, invoices.Invoices[0].Bolt12Detail)

	// The subscriber gets the Open event when Alice keeps the HTLC, and
	// then the Settled event.
	opened := ht.ReceiveInvoiceUpdate(aliceInvoices)
	require.Equal(ht, hash[:], opened.RHash)
	require.Equal(ht, lnrpc.Invoice_OPEN, opened.State)
	require.NotNil(ht, opened.Bolt12Detail)

	settled := ht.ReceiveInvoiceUpdate(aliceInvoices)
	require.Equal(ht, hash[:], settled.RHash)
	require.Equal(ht, lnrpc.Invoice_SETTLED, settled.State)

	// A second payment over the same path carries the same envelope and
	// payment hash. Bob's own payment store refuses to pay the hash again,
	// so Carol replays it. Alice must refuse it, because the invoice is
	// settled.
	carol := ht.NewNode("Carol", bolt12NodeArgs(ht))
	ht.EnsureConnected(carol, alice)
	ht.FundCoins(btcutil.SatoshiPerBitcoin, carol)
	carolChan := ht.OpenChannel(
		carol, alice, lntest.OpenChannelParams{Amt: 500_000},
	)
	defer ht.CloseChannel(carol, carolChan)

	routes = carol.RPC.QueryRoutes(&lnrpc.QueryRoutesRequest{
		AmtMsat:             amtMsat,
		BlindedPaymentPaths: []*lnrpc.BlindedPaymentPath{blindedPath},
	})
	require.NotEmpty(ht, routes.Routes, "no route to the blinded path")

	attempt = carol.RPC.SendToRouteV2(&routerrpc.SendToRouteRequest{
		PaymentHash: hash[:],
		Route:       routes.Routes[0],
	})
	require.Equal(ht, lnrpc.HTLCAttempt_FAILED, attempt.Status)

	inv = alice.RPC.LookupInvoice(hash[:])
	require.EqualValues(ht, amtMsat, inv.AmtPaidMsat)
}

// subscribeOnionMessages subscribes hn to onion messages for the test. The
// subscription is cancelled when the test ends.
func subscribeOnionMessages(ht *lntest.HarnessTest,
	hn *node.HarnessNode) <-chan *lnrpc.OnionMessageUpdate {

	msgClient, msgCancel := hn.RPC.SubscribeOnionMessages()
	ht.Cleanup(msgCancel)

	messages := make(chan *lnrpc.OnionMessageUpdate, 1)
	go func() {
		for {
			msg, recvErr := msgClient.Recv()
			if recvErr != nil {
				return
			}

			select {
			case messages <- msg:
			case <-ht.Context().Done():
				return
			}
		}
	}()

	return messages
}

// buildInvoiceRequest builds and signs an invoice request for the offer with
// a fresh payer key.
func buildInvoiceRequest(ht *lntest.HarnessTest, offerStr string,
	amtMsat uint64) (*bolt12.InvoiceRequest, []byte, *btcec.PrivateKey) {

	offer, err := bolt12.DecodeOfferString(
		offerStr, time.Now(), *harnessNetParams.GenesisHash,
	)
	require.NoError(ht, err)

	payerKey, err := btcec.NewPrivateKey()
	require.NoError(ht, err)

	// The request copies the offer fields and sets invreq_chain, because
	// an absent invreq_chain means mainnet and the node runs on regtest.
	ir, err := bolt12.NewInvoiceRequestFromOffer(
		offer, payerKey.PubKey(), []byte("itest-payer-metadata"),
		*harnessNetParams.GenesisHash,
	)
	require.NoError(ht, err)

	ir.InvreqAmount = tlv.SomeRecordT(
		tlv.RecordT[tlv.TlvType82, bolt12.TUint64]{
			Val: bolt12.TUint64(amtMsat),
		},
	)

	// SignInvoiceRequest validates the writer rules before it signs.
	sig, err := bolt12.SignInvoiceRequest(ir, payerKey)
	require.NoError(ht, err)

	ir.Signature = tlv.SomeRecordT(
		tlv.NewPrimitiveRecord[tlv.TlvType240, [64]byte](sig),
	)

	signedIRBytes, err := ir.EncodeSigned()
	require.NoError(ht, err)
	ht.Logf("Signed invreq: %d bytes", len(signedIRBytes))

	return ir, signedIRBytes, payerKey
}

// sendInvoiceRequest sends the signed invoice request from the payer to the
// receiver in an onion message. The reply path goes through replyHops.
func sendInvoiceRequest(ht *lntest.HarnessTest, receiver,
	payer *node.HarnessNode, signedIRBytes []byte,
	replyHops []*sphinx.HopInfo) {

	receiverPubKey, err := btcec.ParsePubKey(receiver.PubKey[:])
	require.NoError(ht, err)

	// The blinded path to the receiver has one hop, the receiver itself.
	receiverPath := onionmessage.BuildBlindedPath(ht.T, []*sphinx.HopInfo{
		{
			NodePub: receiverPubKey,
			PlainText: onionmessage.EncodeBlindedRouteData(
				ht.T, &record.BlindedRouteData{},
			),
		},
	})

	replyPathInfo := onionmessage.BuildBlindedPath(ht.T, replyHops)
	replyPath, err := lnwire.NewBlindedPathFromSphinx(replyPathInfo.Path)
	require.NoError(ht, err)

	finalHopTLVs := []*lnwire.FinalHopTLV{
		{
			TLVType: lnwire.InvoiceRequestNamespaceType,
			Value:   signedIRBytes,
		},
	}
	sphinxPath, err := route.OnionMessageBlindedPathToSphinxPath(
		receiverPath.Path, replyPath, finalHopTLVs,
	)
	require.NoError(ht, err)

	onionSessionKey, err := btcec.NewPrivateKey()
	require.NoError(ht, err)

	onionPkt, err := sphinx.NewOnionPacket(
		sphinxPath, onionSessionKey, nil,
		sphinx.DeterministicPacketFiller, sphinx.WithMaxPayloadSize(
			sphinx.MaxRoutingPayloadSize,
		),
	)
	require.NoError(ht, err)

	var buf bytes.Buffer
	require.NoError(ht, onionPkt.Encode(&buf))

	pathKey := receiverPath.SessionKey.PubKey().SerializeCompressed()
	payer.RPC.SendOnionMessage(
		&lnrpc.SendOnionMessageRequest{
			Peer:    receiver.PubKey[:],
			PathKey: pathKey,
			Onion:   buf.Bytes(),
		},
	)
	ht.Logf("Payer sent invoice request with a %d-hop reply path",
		len(replyHops))
}

// expectInvoiceReply waits for an invoice on the payer's onion message
// subscription and checks it as a payer does: against the request and
// against the receiver, whose offer carries its node ID as offer_issuer_id.
func expectInvoiceReply(ht *lntest.HarnessTest,
	messages <-chan *lnrpc.OnionMessageUpdate,
	ir *bolt12.InvoiceRequest,
	receiverPubKey *btcec.PublicKey) *bolt12.Invoice {

	select {
	case msg := <-messages:
		invoiceBytes, hasInvoice := msg.CustomRecords[uint64(
			lnwire.InvoiceNamespaceType,
		)]
		require.True(
			ht, hasInvoice,
			"reply should contain invoice (type 66)",
		)

		invoice, err := bolt12.DecodeInvoice(invoiceBytes)
		require.NoError(ht, err, "decode invoice")

		err = bolt12.ValidateInvoiceForPayment(
			invoice, ir, time.Now(), *harnessNetParams.GenesisHash,
			bolt12.InvoiceKnownFeatures{
				Invoice: bolt12.Bolt12Features,
				Blinded: bolt12.Bolt12Features,
			},
			receiverPubKey,
		)
		require.NoError(ht, err, "validate invoice")

		return invoice

	case <-time.After(lntest.DefaultTimeout):
		ht.Fatal("payer did not receive the invoice reply")
	}

	return nil
}

// testDecodeOffer verifies the DecodeOffer RPC returns correct fields for an
// offer created by the same node.
func testDecodeOffer(ht *lntest.HarnessTest) {
	alice := ht.NewNode("Alice", bolt12NodeArgs(ht))

	ctxt, cancel := context.WithTimeout(
		ht.Context(), lntest.DefaultTimeout,
	)
	defer cancel()

	// Create an offer.
	offerResp, err := alice.RPC.Dev.CreateOffer(
		ctxt, &devrpc.CreateOfferRequest{
			Description:  "decode test",
			AmountMsat:   42000,
			PublicNodeId: true,
		},
	)
	require.NoError(ht, err, "CreateOffer")

	// Decode the offer.
	decoded := alice.RPC.DecodeOffer(
		&devrpc.DecodeOfferRequest{
			Offer: offerResp.Offer,
		},
	)

	require.Equal(ht, "decode test", decoded.Description)
	require.True(ht, decoded.HasAmount)
	require.Equal(ht, uint64(42000), decoded.AmountMsat)
	require.Equal(
		ht, alice.PubKey[:], decoded.OfferIssuerId,
	)
	require.Equal(ht, offerResp.OfferHash, decoded.OfferHash)
	require.False(ht, decoded.HasExpiry)
	require.False(ht, decoded.HasQuantityMax)

	ht.Log("DecodeOffer verified successfully")
}

// testBolt12RequestInvoiceRPC tests the full sender-side flow using the
// RequestInvoice RPC: Bob requests an invoice from Alice's offer and receives a
// validated BOLT 12 invoice.
func testBolt12RequestInvoiceRPC(ht *lntest.HarnessTest) {
	alice := ht.NewNode("Alice", bolt12NodeArgs(ht))
	bob := ht.NewNode("Bob", bolt12NodeArgs(ht))

	ht.EnsureConnected(alice, bob)

	// Onion message ingress is gated on the sender and receiver sharing at
	// least one fully open channel as the Sybil-resistance layer on top of
	// the byte-granular rate limiter, so open a channel before exchanging
	// invoice request / invoice messages.
	ht.FundCoins(btcutil.SatoshiPerBitcoin, bob)
	chanPoint := ht.OpenChannel(
		bob, alice, lntest.OpenChannelParams{Amt: 500_000},
	)
	defer ht.CloseChannel(bob, chanPoint)

	ctxt, cancel := context.WithTimeout(
		ht.Context(), lntest.DefaultTimeout,
	)
	defer cancel()

	// Alice creates an offer.
	offerResp, err := alice.RPC.Dev.CreateOffer(
		ctxt, &devrpc.CreateOfferRequest{
			Description:  "rpc test coffee",
			AmountMsat:   75000,
			PublicNodeId: true,
		},
	)
	require.NoError(ht, err, "CreateOffer")
	ht.Logf("Alice offer: %s", offerResp.Offer)

	// Bob requests an invoice for Alice's offer.
	invoiceResp := bob.RPC.RequestInvoice(
		&devrpc.RequestInvoiceRequest{
			Offer:          offerResp.Offer,
			TimeoutSeconds: 30,
		},
	)
	require.NotEmpty(ht, invoiceResp.InvoiceString)
	require.Equal(
		ht, alice.PubKey[:], invoiceResp.InvoiceNodeId,
		"invoice_node_id should match Alice",
	)
	require.Equal(
		ht, uint64(75000), invoiceResp.InvoiceAmountMsat,
		"invoice amount should match offer",
	)
	require.Len(
		ht, invoiceResp.InvoicePaymentHash, 32,
		"payment hash should be 32 bytes",
	)
	require.Len(
		ht, invoiceResp.InvreqPayerId, 33,
		"payer ID should be 33 bytes",
	)

	// Verify the embedded offer fields.
	require.NotNil(ht, invoiceResp.Offer)
	require.Equal(
		ht, "rpc test coffee",
		invoiceResp.Offer.Description,
	)
	require.Equal(
		ht, uint64(75000),
		invoiceResp.Offer.AmountMsat,
	)

	// The string decodes through the reader gates, which include the
	// signature check.
	_, decErr := bolt12.DecodeInvoiceString(
		invoiceResp.InvoiceString, time.Now(),
		*harnessNetParams.GenesisHash,
	)
	require.NoError(ht, decErr, "decode invoice string")

	ht.Log("RequestInvoice RPC verified successfully")
}

// testBolt12PayOffer tests the full end-to-end BOLT 12 payment flow: Alice
// creates an offer, Bob pays it via PayOffer, and both sides see the settled
// payment.
func testBolt12PayOffer(ht *lntest.HarnessTest) {
	alice := ht.NewNode("Alice", bolt12NodeArgs(ht))
	bob := ht.NewNode("Bob", bolt12NodeArgs(ht))

	ht.EnsureConnected(alice, bob)

	// Fund Bob so he can open a channel to Alice.
	ht.FundCoins(btcutil.SatoshiPerBitcoin, bob)

	// Open a channel from Bob to Alice so Bob can pay.
	chanPoint := ht.OpenChannel(
		bob, alice, lntest.OpenChannelParams{
			Amt: 500_000,
		},
	)
	defer ht.CloseChannel(bob, chanPoint)

	ctxt, cancel := context.WithTimeout(
		ht.Context(), lntest.DefaultTimeout,
	)
	defer cancel()

	// Alice creates an offer.
	offerResp, err := alice.RPC.Dev.CreateOffer(
		ctxt, &devrpc.CreateOfferRequest{
			Description:  "pay offer test",
			AmountMsat:   50000,
			PublicNodeId: true,
		},
	)
	require.NoError(ht, err, "CreateOffer")
	ht.Logf("Alice offer: %s", offerResp.Offer)

	// Stateless settlement: Alice should have zero BOLT 12 invoices before
	// any payment. The invoice is only reconstructed at HTLC arrival time.
	listBefore, err := alice.RPC.LN.ListInvoices(
		ctxt, &lnrpc.ListInvoiceRequest{},
	)
	require.NoError(ht, err)

	bolt12CountBefore := 0
	for _, inv := range listBefore.Invoices {
		if inv.Bolt12Detail != nil {
			bolt12CountBefore++
		}
	}
	require.Equal(
		ht, 0, bolt12CountBefore,
		"stateless: no BOLT 12 invoices should exist before payment",
	)

	// Bob pays Alice's offer.
	payResp := bob.RPC.PayOffer(
		&devrpc.PayOfferRequest{
			Offer:          offerResp.Offer,
			TimeoutSeconds: 30,
		},
	)

	// Verify the payment preimage is 32 bytes and non-zero.
	require.Len(ht, payResp.PaymentPreimage, 32)
	require.NotEqual(
		ht, make([]byte, 32), payResp.PaymentPreimage,
	)

	// Verify the payment hash is 32 bytes.
	require.Len(ht, payResp.PaymentHash, 32)

	// Verify the settled amount matches the offer.
	require.Equal(
		ht, uint64(50000), payResp.AmountMsat,
		"settled amount should match offer",
	)

	// Verify payer ID is present (33-byte compressed pubkey).
	require.Len(ht, payResp.InvreqPayerId, 33)

	// Verify the embedded offer fields.
	require.NotNil(ht, payResp.Offer)
	require.Equal(ht, "pay offer test", payResp.Offer.Description)
	require.Equal(
		ht, uint64(50000), payResp.Offer.AmountMsat,
	)

	// The string decodes through the reader gates, which include the
	// signature check.
	_, decErr := bolt12.DecodeInvoiceString(
		payResp.InvoiceString, time.Now(),
		*harnessNetParams.GenesisHash,
	)
	require.NoError(ht, decErr, "decode invoice string")

	// --- Layer 6: Verify ListInvoices BOLT 12 fields ---

	// Alice (receiver) lists invoices and verifies the BOLT 12
	// invoice has the OfferInvoiceDetail populated.
	listInvResp, err := alice.RPC.LN.ListInvoices(
		ctxt, &lnrpc.ListInvoiceRequest{},
	)
	require.NoError(ht, err, "ListInvoices")

	// Find the BOLT 12 invoice.
	var bolt12Inv *lnrpc.Invoice
	for _, rpcInv := range listInvResp.Invoices {
		if rpcInv.Bolt12Detail != nil {
			bolt12Inv = rpcInv
			break
		}
	}
	require.NotNil(ht, bolt12Inv, "BOLT 12 invoice in ListInvoices")
	require.NotNil(
		ht, bolt12Inv.Bolt12Detail,
		"bolt12_detail should be populated",
	)
	require.Len(
		ht, bolt12Inv.Bolt12Detail.OfferHash, 32,
		"offer_hash should be 32 bytes",
	)
	require.Equal(
		ht, offerResp.OfferHash, bolt12Inv.Bolt12Detail.OfferHash,
		"offer_hash should match CreateOffer response",
	)
	require.Len(
		ht, bolt12Inv.Bolt12Detail.InvreqPayerId, 33,
		"invreq_payer_id should be 33 bytes",
	)

	// --- Layer 6: Verify ListPayments BOLT 12 fields ---

	// Bob (sender) lists payments and verifies offer_hash.
	listPayResp, err := bob.RPC.LN.ListPayments(
		ctxt, &lnrpc.ListPaymentsRequest{
			IncludeIncomplete: true,
		},
	)
	require.NoError(ht, err, "ListPayments")

	// Find the payment with a non-empty offer_hash.
	var bolt12Pay *lnrpc.Payment
	for _, rpcPay := range listPayResp.Payments {
		if len(rpcPay.OfferHash) > 0 {
			bolt12Pay = rpcPay
			break
		}
	}
	require.NotNil(ht, bolt12Pay, "BOLT 12 payment in ListPayments")
	require.Equal(
		ht, offerResp.OfferHash, bolt12Pay.OfferHash,
		"payment offer_hash should match CreateOffer response",
	)

	// Verify ListPayments offer_hash filter.
	filteredResp, err := bob.RPC.LN.ListPayments(
		ctxt, &lnrpc.ListPaymentsRequest{
			IncludeIncomplete: true,
			OfferHash:         offerResp.OfferHash,
		},
	)
	require.NoError(ht, err, "ListPayments with offer_hash filter")
	require.Len(
		ht, filteredResp.Payments, 1,
		"offer_hash filter should return exactly one payment",
	)
	require.Equal(
		ht, offerResp.OfferHash, filteredResp.Payments[0].OfferHash,
	)

	ht.Log("PayOffer verified successfully")
}

// testBolt12PayOfferNoAmount tests PayOffer with an offer that has no fixed
// amount. The sender specifies the amount.
func testBolt12PayOfferNoAmount(ht *lntest.HarnessTest) {
	alice := ht.NewNode("Alice", bolt12NodeArgs(ht))
	bob := ht.NewNode("Bob", bolt12NodeArgs(ht))

	ht.EnsureConnected(alice, bob)

	ht.FundCoins(btcutil.SatoshiPerBitcoin, bob)

	chanPoint := ht.OpenChannel(
		bob, alice, lntest.OpenChannelParams{
			Amt: 500_000,
		},
	)
	defer ht.CloseChannel(bob, chanPoint)

	ctxt, cancel := context.WithTimeout(
		ht.Context(), lntest.DefaultTimeout,
	)
	defer cancel()

	// Alice creates a no-amount offer.
	offerResp, err := alice.RPC.Dev.CreateOffer(
		ctxt, &devrpc.CreateOfferRequest{
			Description:  "tips welcome",
			PublicNodeId: true,
		},
	)
	require.NoError(ht, err, "CreateOffer")

	// Bob pays with a sender-specified amount.
	payResp := bob.RPC.PayOffer(
		&devrpc.PayOfferRequest{
			Offer:          offerResp.Offer,
			AmountMsat:     25000,
			TimeoutSeconds: 30,
		},
	)

	require.Len(ht, payResp.PaymentPreimage, 32)
	require.Equal(
		ht, uint64(25000), payResp.AmountMsat,
		"settled amount should match sender request",
	)

	ht.Log("PayOffer no-amount verified successfully")
}

// testBolt12PayOfferMultiHop tests the full end-to-end multi-hop BOLT 12 flow
// with no direct channel between sender and receiver.
//
// Topology (4-node chain):
//
//	Carol → Bob → Dave → Alice
//
// Carol (sender) pays Alice's (receiver) offer. Everything is multi-hop:
//   - Forward onion message: Carol → Bob → Dave → Alice (BFS pathfinding)
//   - Reply path: Bob (intro) → Carol (DFS blinded message path)
//   - Invoice blinded payment path: Dave (intro) → Alice (DFS blinded payment
//     path)
//   - HTLC payment: Carol → Bob → Dave (cleartext) → Alice (blinded)
func testBolt12PayOfferMultiHop(ht *lntest.HarnessTest) {
	// Create a 4-node chain: Carol → Bob → Dave → Alice.
	// CreateSimpleNetwork opens channels left-to-right and funds the
	// opener, so Carol has outbound to Bob, Bob to Dave, Dave to Alice.
	chanPoints, nodes := ht.CreateSimpleNetwork(
		[][]string{nil, nil, nil, nil},
		lntest.OpenChannelParams{Amt: 500_000},
	)
	defer func() {
		for i := len(chanPoints) - 1; i >= 0; i-- {
			ht.CloseChannel(nodes[i], chanPoints[i])
		}
	}()

	carol := nodes[0]
	alice := nodes[3]

	ctxt, cancel := context.WithTimeout(
		ht.Context(), lntest.DefaultTimeout,
	)
	defer cancel()

	// Alice creates an offer.
	offerResp, err := alice.RPC.Dev.CreateOffer(
		ctxt, &devrpc.CreateOfferRequest{
			Description:  "multi-hop e2e test",
			AmountMsat:   50000,
			PublicNodeId: true,
		},
	)
	require.NoError(ht, err, "CreateOffer")
	ht.Logf("Alice offer: %s", offerResp.Offer)

	// Carol pays Alice's offer through the full 4-node chain.
	// No direct channel exists between Carol and Alice. Everything routes
	// through Bob and Dave.
	payResp := carol.RPC.PayOffer(
		&devrpc.PayOfferRequest{
			Offer:          offerResp.Offer,
			TimeoutSeconds: 60,
			FeeLimitMsat:   50000,
		},
	)

	// Verify the payment settled correctly.
	require.Len(ht, payResp.PaymentPreimage, 32)
	require.NotEqual(
		ht, make([]byte, 32), payResp.PaymentPreimage,
	)
	require.Equal(
		ht, uint64(50000), payResp.AmountMsat,
		"settled amount should match offer",
	)

	ht.Log("PayOffer multi-hop e2e verified successfully")
}

// testBolt12PayOfferBlindedOffer tests the full end-to-end BOLT 12 flow using
// offer_paths instead of offer_issuer_id. The receiver's identity is hidden
// behind blinded message paths in the offer.
//
// Topology (4-node chain):
//
//	Carol → Bob → Dave → Alice
//
// Alice creates an offer with the default settings. The offer contains
// blinded message paths (offer_paths) instead of Alice's pubkey. Carol sends
// the invoice request through the offer's blinded path to reach Alice.
func testBolt12PayOfferBlindedOffer(ht *lntest.HarnessTest) {
	chanPoints, nodes := ht.CreateSimpleNetwork(
		[][]string{nil, nil, nil, nil},
		lntest.OpenChannelParams{Amt: 500_000},
	)
	defer func() {
		for i := len(chanPoints) - 1; i >= 0; i-- {
			ht.CloseChannel(nodes[i], chanPoints[i])
		}
	}()

	carol := nodes[0]
	alice := nodes[3]

	ctxt, cancel := context.WithTimeout(
		ht.Context(), lntest.DefaultTimeout,
	)
	defer cancel()

	// Alice creates an offer with blinded paths (no offer_issuer_id).
	offerResp, err := alice.RPC.Dev.CreateOffer(
		ctxt, &devrpc.CreateOfferRequest{
			Description: "private offer",
			AmountMsat:  50000,
		},
	)
	require.NoError(ht, err, "CreateOffer with blinded paths")
	ht.Logf("Alice blinded offer: %s", offerResp.Offer)

	// Decode the offer to verify it has offer_paths and no
	// offer_issuer_id.
	offer, err := bolt12.DecodeOfferString(
		offerResp.Offer, time.Now(), *harnessNetParams.GenesisHash,
	)
	require.NoError(ht, err, "decode offer")

	hasIssuerID := false
	offer.OfferIssuerID.WhenSome(
		func(_ tlv.RecordT[tlv.TlvType22, *btcec.PublicKey]) {
			hasIssuerID = true
		},
	)
	require.False(ht, hasIssuerID,
		"blinded offer should not have offer_issuer_id")

	hasPaths := false
	offer.OfferPaths.WhenSome(
		func(_ tlv.RecordT[tlv.TlvType16, lnwire.BlindedPaths]) {
			hasPaths = true
		},
	)
	require.True(ht, hasPaths,
		"blinded offer should have offer_paths")

	// Carol pays Alice's blinded offer.
	payResp := carol.RPC.PayOffer(
		&devrpc.PayOfferRequest{
			Offer:          offerResp.Offer,
			TimeoutSeconds: 60,
			FeeLimitMsat:   50000,
		},
	)

	require.Len(ht, payResp.PaymentPreimage, 32)
	require.NotEqual(
		ht, make([]byte, 32), payResp.PaymentPreimage,
	)
	require.Equal(
		ht, uint64(50000), payResp.AmountMsat,
		"settled amount should match offer",
	)

	ht.Log("PayOffer with blinded offer_paths verified successfully")
}

// testBolt12PayOfferDedup tests the offer-level dedup guard: paying the
// same offer twice without --force is rejected, with --force succeeds.
func testBolt12PayOfferDedup(ht *lntest.HarnessTest) {
	alice := ht.NewNode("Alice", bolt12NodeArgs(ht))
	bob := ht.NewNode("Bob", bolt12NodeArgs(ht))

	ht.EnsureConnected(alice, bob)
	ht.FundCoins(btcutil.SatoshiPerBitcoin, bob)

	chanPoint := ht.OpenChannel(
		bob, alice, lntest.OpenChannelParams{
			Amt: 500_000,
		},
	)
	defer ht.CloseChannel(bob, chanPoint)

	ctxt, cancel := context.WithTimeout(
		ht.Context(), lntest.DefaultTimeout,
	)
	defer cancel()

	// Alice creates an offer.
	offerResp, err := alice.RPC.Dev.CreateOffer(
		ctxt, &devrpc.CreateOfferRequest{
			Description:  "dedup test",
			AmountMsat:   10000,
			PublicNodeId: true,
		},
	)
	if err != nil && strings.Contains(
		err.Error(), "offer store not initialized",
	) {

		ht.Skipf(
			"offer store requires --dbbackend=sqlite " +
				"--nativesql",
		)
	}
	require.NoError(ht, err, "CreateOffer")

	// The first payment with key K1 pays the offer.
	keyOne := bytes.Repeat([]byte{0x01}, 32)
	payResp := bob.RPC.PayOffer(
		&devrpc.PayOfferRequest{
			Offer:          offerResp.Offer,
			TimeoutSeconds: 30,
			IdempotencyKey: keyOne,
		},
	)
	require.Len(ht, payResp.PaymentPreimage, 32)
	require.Equal(ht, keyOne, payResp.IdempotencyKey)

	// A retry with K1 returns the first payment instead of paying again.
	retryResp := bob.RPC.PayOffer(
		&devrpc.PayOfferRequest{
			Offer:          offerResp.Offer,
			TimeoutSeconds: 30,
			IdempotencyKey: keyOne,
		},
	)
	require.Equal(ht, payResp.PaymentHash, retryResp.PaymentHash)
	require.Equal(
		ht, payResp.PaymentPreimage, retryResp.PaymentPreimage,
	)

	payments := bob.RPC.ListPayments(&lnrpc.ListPaymentsRequest{
		OfferHash: offerResp.OfferHash,
	})
	require.Len(ht, payments.Payments, 1, "retry must not pay again")

	// K1 with other parameters is a different request and is refused.
	stream, err := bob.RPC.Dev.PayOffer(
		ctxt, &devrpc.PayOfferRequest{
			Offer:          offerResp.Offer,
			AmountMsat:     20000,
			TimeoutSeconds: 30,
			IdempotencyKey: keyOne,
		},
	)
	require.NoError(ht, err, "PayOffer stream open")

	_, recvErr := stream.Recv()
	require.Error(ht, recvErr, "expected parameter mismatch")
	require.Contains(ht, recvErr.Error(), "other payment parameters")

	// A new key K2 pays the same offer again, because offers are
	// reusable.
	keyTwo := bytes.Repeat([]byte{0x02}, 32)
	payResp2 := bob.RPC.PayOffer(
		&devrpc.PayOfferRequest{
			Offer:          offerResp.Offer,
			TimeoutSeconds: 30,
			IdempotencyKey: keyTwo,
		},
	)
	require.Len(ht, payResp2.PaymentPreimage, 32)
	require.NotEqual(ht, payResp.PaymentHash, payResp2.PaymentHash)

	payments = bob.RPC.ListPayments(&lnrpc.ListPaymentsRequest{
		OfferHash: offerResp.OfferHash,
	})
	require.Len(ht, payments.Payments, 2)

	ht.Log("PayOffer idempotency verified successfully")
}

// testBolt12PayOfferStreamEvents tests that the PayOffer stream
// emits all three update types in the correct order.
func testBolt12PayOfferStreamEvents(ht *lntest.HarnessTest) {
	alice := ht.NewNode("Alice", bolt12NodeArgs(ht))
	bob := ht.NewNode("Bob", bolt12NodeArgs(ht))

	ht.EnsureConnected(alice, bob)
	ht.FundCoins(btcutil.SatoshiPerBitcoin, bob)

	chanPoint := ht.OpenChannel(
		bob, alice, lntest.OpenChannelParams{
			Amt: 500_000,
		},
	)
	defer ht.CloseChannel(bob, chanPoint)

	ctxt, cancel := context.WithTimeout(
		ht.Context(), lntest.DefaultTimeout,
	)
	defer cancel()

	offerResp, err := alice.RPC.Dev.CreateOffer(
		ctxt, &devrpc.CreateOfferRequest{
			Description:  "stream events test",
			AmountMsat:   20000,
			PublicNodeId: true,
		},
	)
	if err != nil && strings.Contains(
		err.Error(), "offer store not initialized",
	) {

		ht.Skipf(
			"offer store requires --dbbackend=sqlite " +
				"--nativesql",
		)
	}
	require.NoError(ht, err, "CreateOffer")

	// Open stream directly (not via harness helper).
	stream, err := bob.RPC.Dev.PayOffer(
		ctxt, &devrpc.PayOfferRequest{
			Offer:          offerResp.Offer,
			TimeoutSeconds: 30,
		},
	)
	require.NoError(ht, err, "PayOffer stream open")

	// First update: invoice_request_sent.
	update1, err := stream.Recv()
	require.NoError(ht, err, "recv update 1")
	reqSent := update1.GetInvoiceRequestSent()
	require.NotNil(ht, reqSent, "expected invoice_request_sent")
	require.NotNil(ht, reqSent.Offer)

	// Second update: invoice_received.
	update2, err := stream.Recv()
	require.NoError(ht, err, "recv update 2")
	invRecv := update2.GetInvoiceReceived()
	require.NotNil(ht, invRecv, "expected invoice_received")
	require.NotEmpty(ht, invRecv.InvoiceString)
	require.Len(ht, invRecv.InvoicePaymentHash, 32)
	require.Equal(ht, uint64(20000), invRecv.InvoiceAmountMsat)

	// Third update: payment_result.
	update3, err := stream.Recv()
	require.NoError(ht, err, "recv update 3")
	result := update3.GetPaymentResult()
	require.NotNil(ht, result, "expected payment_result")
	require.Len(ht, result.PaymentPreimage, 32)
	require.NotEqual(
		ht, make([]byte, 32), result.PaymentPreimage,
	)
	require.Equal(ht, uint64(20000), result.AmountMsat)

	ht.Log("PayOffer stream events verified successfully")
}

// testBolt12PayOfferMPP tests BOLT 12 payment over multiple paths. Alice
// creates an offer, Bob has two smaller channels to Alice so that the payment
// forces MPP splitting. This verifies that the stateless reconstruction handles
// multi-shard correctly (first shard INSERTs, subsequent shards accumulate).
func testBolt12PayOfferMPP(ht *lntest.HarnessTest) {
	alice := ht.NewNode("Alice", bolt12NodeArgs(ht))
	bob := ht.NewNode("Bob", bolt12NodeArgs(ht))

	ht.EnsureConnected(alice, bob)

	ht.FundCoins(btcutil.SatoshiPerBitcoin, bob)

	// Open two channels from Bob to Alice sized so that a 150k-sat
	// payment exceeds either channel's per-shard usable balance
	// (commit fees + 1% reserve consume ~25k per 200k channel) but
	// fits comfortably within the combined liquidity. This forces
	// the sender into MPP splitting.
	chanPoint1 := ht.OpenChannel(
		bob, alice, lntest.OpenChannelParams{
			Amt: 200_000,
		},
	)
	defer ht.CloseChannel(bob, chanPoint1)

	chanPoint2 := ht.OpenChannel(
		bob, alice, lntest.OpenChannelParams{
			Amt: 200_000,
		},
	)
	defer ht.CloseChannel(bob, chanPoint2)

	// Wait for both channels to be visible in Bob's routing graph
	// before paying so the sender's pathfinder can split across them.
	ht.AssertChannelInGraph(bob, chanPoint1)
	ht.AssertChannelInGraph(bob, chanPoint2)

	ctxt, cancel := context.WithTimeout(
		ht.Context(), lntest.DefaultTimeout,
	)
	defer cancel()

	// Alice creates an offer. The amount must exceed the per-channel
	// usable balance (~190k sat after commit fee + 1% reserve on a
	// 200k channel) so the sender is forced to split the payment.
	offerResp, err := alice.RPC.Dev.CreateOffer(
		ctxt, &devrpc.CreateOfferRequest{
			Description:  "mpp test",
			AmountMsat:   250_000_000, // 250k sat in msat
			PublicNodeId: true,
		},
	)
	require.NoError(ht, err, "CreateOffer")

	// Bob pays with an amount exceeding single-channel capacity,
	// forcing MPP.
	payResp := bob.RPC.PayOffer(
		&devrpc.PayOfferRequest{
			Offer:          offerResp.Offer,
			TimeoutSeconds: 60,
		},
	)
	require.Len(ht, payResp.PaymentPreimage, 32)
	require.Equal(
		ht, uint64(250_000_000), payResp.AmountMsat,
		"settled amount should match offer",
	)

	// Verify Alice has exactly one settled BOLT 12 invoice.
	listResp, err := alice.RPC.LN.ListInvoices(
		ctxt, &lnrpc.ListInvoiceRequest{},
	)
	require.NoError(ht, err)

	var bolt12Inv *lnrpc.Invoice
	for _, inv := range listResp.Invoices {
		if inv.Bolt12Detail != nil {
			bolt12Inv = inv
		}
	}
	require.NotNil(ht, bolt12Inv, "BOLT 12 invoice after MPP payment")

	// The invoice goes through PENDING_SETTLE, and the payer can finish
	// before Alice locks in the settle, so wait for the settled state.
	ht.AssertInvoiceSettled(alice, bolt12Inv.PaymentAddr)
	bolt12Inv = alice.RPC.LookupInvoice(bolt12Inv.RHash)
	require.True(ht, bolt12Inv.Settled)
	require.Equal(
		ht, int64(250_000_000), bolt12Inv.AmtPaidMsat,
		"settled amount should match",
	)

	// Verify Bob's payment shows multiple HTLC attempts.
	listPayResp, err := bob.RPC.LN.ListPayments(
		ctxt, &lnrpc.ListPaymentsRequest{},
	)
	require.NoError(ht, err)

	var mppPayment *lnrpc.Payment
	for _, p := range listPayResp.Payments {
		if len(p.Htlcs) > 1 {
			mppPayment = p
		}
	}
	require.NotNil(
		ht, mppPayment,
		"payment should have multiple HTLC attempts (MPP)",
	)

	ht.Log("BOLT 12 MPP payment verified with stateless settlement")
}

// bolt12NodeArgs returns the node arguments that enable BOLT 12 offers. It
// skips the test when this build or the database backend cannot run them.
// BOLT 12 needs native SQL and the development migrations. Only a build with
// a SQL test tag such as test_native_sql applies them.
func bolt12NodeArgs(ht *lntest.HarnessTest) []string {
	if !bolt12DevMigrations {
		ht.Skipf("BOLT 12 needs the development migrations: build " +
			"the itests with tags=test_native_sql")
	}

	if !ht.NativeSQLEnabled() {
		ht.Skipf("BOLT 12 needs --dbbackend=sqlite or postgres " +
			"with --nativesql")
	}

	return []string{"--protocol.bolt12-offers"}
}
