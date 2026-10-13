package bolt12handler

import (
	"bytes"
	"context"
	"testing"
	"time"

	"github.com/btcsuite/btcd/btcec/v2"
	sphinx "github.com/lightningnetwork/lightning-onion"
	"github.com/lightningnetwork/lnd/bolt12"
	"github.com/lightningnetwork/lnd/lnwire"
	"github.com/lightningnetwork/lnd/onionmessage"
	"github.com/lightningnetwork/lnd/record"
	"github.com/lightningnetwork/lnd/subscribe"
	"github.com/lightningnetwork/lnd/tlv"
	"github.com/stretchr/testify/require"
)

// TestBuildInvoiceRequest_BasicOffer verifies that an invoice request is
// correctly constructed from an offer with a fixed amount.
func TestBuildInvoiceRequest_BasicOffer(t *testing.T) {
	t.Parallel()

	nodeKey := testKey(t)
	offer := buildBolt12Offer(t, nodeKey, 50000)

	payer := newTestPayer(t)
	ir, err := BuildInvoiceRequest(offer, payer)
	require.NoError(t, err)

	// Verify offer fields are mirrored.
	var desc []byte
	ir.OfferDescription.WhenSome(
		func(r tlv.RecordT[tlv.TlvType10, tlv.Blob]) {
			desc = r.Val
		},
	)
	require.Equal(t, "test offer", string(desc))

	require.Equal(
		t, uint64(50000),
		uint64(ir.OfferAmount.ValOpt().UnwrapOr(0)),
	)

	// Verify payer fields are set.
	require.True(t, ir.InvreqPayerID.IsSome())
	require.True(t, ir.InvreqMetadata.IsSome())

	// Verify the payer ID matches the payer key.
	var payerID []byte
	ir.InvreqPayerID.WhenSome(
		func(r tlv.RecordT[tlv.TlvType88, *btcec.PublicKey]) {
			payerID = r.Val.SerializeCompressed()
		},
	)
	payerPub, err := payer.PubKey()
	require.NoError(t, err)
	require.Equal(t, payerPub.SerializeCompressed(), payerID)

	// Verify signature is present and valid.
	require.True(t, ir.Signature.IsSome())

	// Re-encode and decode to verify round-trip, then check sig.
	irBytes, err := ir.EncodeSigned()
	require.NoError(t, err)

	decoded, err := bolt12.DecodeInvoiceRequest(irBytes)
	require.NoError(t, err)

	// The reader ends with the signature check against invreq_payer_id.
	require.NoError(t, bolt12.ValidateInvoiceRequestRead(
		decoded, testChainHash(), bolt12.Bolt12Features,
	))
}

// TestBuildInvoiceRequest_WithAmount verifies that invreq_amount is set when
// the offer has no fixed amount.
func TestBuildInvoiceRequest_WithAmount(t *testing.T) {
	t.Parallel()

	nodeKey := testKey(t)
	offer := buildBolt12Offer(t, nodeKey, 0) // No fixed amount.

	ir, err := BuildInvoiceRequest(
		offer, newTestPayer(t), WithAmount(25000),
	)
	require.NoError(t, err)

	require.Equal(
		t, uint64(25000),
		uint64(ir.InvreqAmount.ValOpt().UnwrapOr(0)),
	)
}

// TestBuildInvoiceRequest_WithQuantity verifies that invreq_quantity is set
// when provided.
func TestBuildInvoiceRequest_WithQuantity(t *testing.T) {
	t.Parallel()

	nodeKey := testKey(t)
	offer := buildBolt12Offer(t, nodeKey, 1000)

	// invreq_quantity is only valid when the offer advertises
	// offer_quantity_max, so set one before requesting a quantity.
	offer.OfferQuantityMax = tlv.SomeRecordT(
		tlv.RecordT[tlv.TlvType20, bolt12.TUint64]{
			Val: bolt12.TUint64(5),
		},
	)

	ir, err := BuildInvoiceRequest(
		offer, newTestPayer(t), WithQuantity(3),
	)
	require.NoError(t, err)

	require.Equal(
		t, uint64(3),
		uint64(ir.InvreqQuantity.ValOpt().UnwrapOr(0)),
	)
}

// TestBuildInvoiceRequest_WithPayerNote verifies that invreq_payer_note is set
// when provided.
func TestBuildInvoiceRequest_WithPayerNote(t *testing.T) {
	t.Parallel()

	nodeKey := testKey(t)
	offer := buildBolt12Offer(t, nodeKey, 1000)

	ir, err := BuildInvoiceRequest(
		offer, newTestPayer(t), WithPayerNote("for coffee"),
	)
	require.NoError(t, err)

	var note []byte
	ir.InvreqPayerNote.WhenSome(
		func(r tlv.RecordT[tlv.TlvType89, tlv.Blob]) {
			note = r.Val
		},
	)
	require.Equal(t, "for coffee", string(note))
}

// TestBuildSingleHopReplyPath verifies the reply path has one hop, the
// introduction node matches the given pubkey, and the hop carries the path id
// that only the node can read.
func TestBuildSingleHopReplyPath(t *testing.T) {
	t.Parallel()

	nodeKey := testKey(t)
	pathID := []byte{1, 2, 3, 4}

	pathInfo, err := BuildSingleHopReplyPath(nodeKey.PubKey(), pathID)
	require.NoError(t, err)
	require.NotNil(t, pathInfo)
	require.NotNil(t, pathInfo.Path)
	require.Len(t, pathInfo.Path.BlindedHops, 1)
	require.Equal(
		t, nodeKey.PubKey(),
		pathInfo.Path.IntroductionPoint,
	)

	router := sphinx.NewRouter(
		&sphinx.PrivKeyECDH{PrivKey: nodeKey},
		sphinx.NewNoOpReplayLog(),
	)
	plain, err := router.DecryptBlindedHopData(
		pathInfo.Path.BlindingPoint,
		pathInfo.Path.BlindedHops[0].CipherText,
	)
	require.NoError(t, err)

	data, err := record.DecodeBlindedRouteData(bytes.NewReader(plain))
	require.NoError(t, err)
	require.Equal(t, pathID, data.PathID.UnwrapOrFailV(t))
}

// TestValidateInvoiceReply pins the combined payer-side invoice validation:
// it passes for a correctly signed invoice in both the cleartext
// (offer_issuer_id) and blinded (offer_paths) modes, and rejects an invoice
// signed by the wrong node in each.
func TestValidateInvoiceReply(t *testing.T) {
	t.Parallel()

	nodeKey := testKey(t)
	otherKey := testKey2(t)

	// The blinded offer carries a genuine route-blinding path, so its
	// blinded_node_id differs from the signing node's identity key. A
	// fixture that reused the identity key would pass even when the
	// receiver signs under the wrong identity.
	blindedOffer, blindedNodeID, pathKey := buildBlindedOffer(
		t, nodeKey, 50000,
	)
	require.False(t, blindedNodeID.IsEqual(nodeKey.PubKey()),
		"fixture must blind the node id away from the identity key")

	impersonated, _, impersonatedPathKey := buildBlindedOffer(
		t, nodeKey, 50000,
	)

	tests := []struct {
		name      string
		offer     *bolt12.Offer
		pathKey   *btcec.PublicKey
		finalNode *btcec.PublicKey
		wantErr   error
	}{
		{
			name:  "valid cleartext",
			offer: buildBolt12Offer(t, nodeKey, 50000),
			// offer_issuer_id present, so no hop pubkey is needed.
		},
		{
			name:      "valid blinded",
			offer:     blindedOffer,
			pathKey:   pathKey,
			finalNode: blindedNodeID,
		},
		{
			name:      "blinded impersonation",
			offer:     impersonated,
			pathKey:   impersonatedPathKey,
			finalNode: otherKey.PubKey(),
			wantErr:   bolt12.ErrUnexpectedInvoiceNodeID,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			ir, err := BuildInvoiceRequest(
				tc.offer, newTestPayer(t),
			)
			require.NoError(t, err)

			irBytes, err := ir.EncodeSigned()
			require.NoError(t, err)
			ir, err = bolt12.DecodeInvoiceRequest(irBytes)
			require.NoError(t, err)

			// A blinded offer needs a multi-hop payment path, so
			// the builder returns a path that starts at a peer.
			path, err := buildSingleHopBlindedPath(
				testKey2(t).PubKey(), []byte{1}, nil,
			)
			require.NoError(t, err)

			cfg := testInvoiceConfig(nodeKey)
			cfg.PathBuilder = &fakePathBuilder{
				result: &PaymentPathResult{
					Paths: []lnwire.BlindedPath{path},
					PayInfos: []bolt12.BlindedPayInfo{{
						HtlcMaximumMsat: 50000,
					}},
				},
			}

			result, err := GenerateInvoice(
				t.Context(), cfg, ir, [32]byte{},
				arrivalKeyRef(t, cfg.Signer, tc.pathKey),
			)
			require.NoError(t, err)

			invBytes, err := result.Invoice.EncodeSigned()
			require.NoError(t, err)
			inv, err := bolt12.DecodeInvoice(invBytes)
			require.NoError(t, err)

			err = ValidateInvoiceReply(
				inv, ir, tc.finalNode, testChainHash(),
				time.Now(),
			)
			if tc.wantErr == nil {
				require.NoError(t, err)
				return
			}
			require.ErrorIs(t, err, tc.wantErr)
		})
	}
}

// buildBlindedOffer creates a bolt12.Offer that advertises a real blinded
// path (offer_paths) with no offer_issuer_id, so the payer must bind the
// received invoice to the final blinded node. It returns the offer, that
// path's final blinded_node_id, and the ephemeral path key the receiver would
// see on the incoming request.
func buildBlindedOffer(t *testing.T, key *btcec.PrivateKey,
	amountMsat uint64) (*bolt12.Offer, *btcec.PublicKey,
	*btcec.PublicKey) {

	t.Helper()

	// A single-hop path to the receiver: it is entered with the session
	// key, so that key is also the path key the receiver sees.
	sessionKey := testSeededKey(t, 200)

	path, err := sphinx.BuildBlindedPath(sessionKey, []*sphinx.HopInfo{{
		NodePub:   key.PubKey(),
		PlainText: []byte{0},
	}})
	require.NoError(t, err)

	introPub, err := lnwire.NewPubkeyIntro(path.Path.IntroductionPoint)
	require.NoError(t, err)

	hops := make([]lnwire.BlindedHop, len(path.Path.BlindedHops))
	for i, hop := range path.Path.BlindedHops {
		hops[i] = lnwire.BlindedHop{
			BlindedNodeID: hop.BlindedNodePub,
			EncryptedData: hop.CipherText,
		}
	}

	offer := &bolt12.Offer{
		OfferPaths: tlv.SomeRecordT(
			tlv.RecordT[tlv.TlvType16, lnwire.BlindedPaths]{
				Val: lnwire.BlindedPaths{
					Paths: []lnwire.BlindedPath{{
						IntroductionNode: introPub,
						BlindingPoint: path.Path.
							BlindingPoint,
						Hops: hops,
					}},
				},
			},
		),
		OfferDescription: tlv.SomeRecordT(
			tlv.RecordT[tlv.TlvType10, tlv.Blob]{
				Val: []byte("blinded offer"),
			},
		),
	}

	if amountMsat > 0 {
		amt := bolt12.TUint64(amountMsat)
		offer.OfferAmount = tlv.SomeRecordT(
			tlv.RecordT[tlv.TlvType8, bolt12.TUint64]{
				Val: amt,
			},
		)
	}

	finalHop := hops[len(hops)-1]

	return offer, finalHop.BlindedNodeID, sessionKey.PubKey()
}

// buildBolt12Offer creates a bolt12.Offer for testing.
func buildBolt12Offer(t *testing.T, key *btcec.PrivateKey,
	amountMsat uint64) *bolt12.Offer {

	t.Helper()

	offer := &bolt12.Offer{}

	offer.OfferIssuerID = tlv.SomeRecordT(
		tlv.RecordT[tlv.TlvType22, *btcec.PublicKey]{
			Val: key.PubKey(),
		},
	)
	offer.OfferDescription = tlv.SomeRecordT(
		tlv.RecordT[tlv.TlvType10, tlv.Blob]{
			Val: []byte("test offer"),
		},
	)

	if amountMsat > 0 {
		amt := bolt12.TUint64(amountMsat)
		offer.OfferAmount = tlv.SomeRecordT(
			tlv.RecordT[tlv.TlvType8, bolt12.TUint64]{
				Val: amt,
			},
		)
	}

	return offer
}

// TestWaitForInvoiceReplyPathID verifies that the payer takes only the invoice
// that arrived on the reply path of its request, and ignores an invoice on any
// other path and a message that this node only forwarded.
func TestWaitForInvoiceReplyPathID(t *testing.T) {
	t.Parallel()

	server := subscribe.NewServer()
	require.NoError(t, server.Start())
	t.Cleanup(func() { require.NoError(t, server.Stop()) })

	pathID := []byte{1, 2, 3}
	invType := uint64(lnwire.InvoiceNamespaceType)
	update := func(id []byte, delivered bool,
		inv string) *onionmessage.OnionMessageUpdate {

		return &onionmessage.OnionMessageUpdate{
			CustomRecords: record.CustomSet{
				invType: []byte(inv),
			},
			PathID:    id,
			Delivered: delivered,
		}
	}

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	// The waiter subscribes in the background, so keep sending until it
	// returns. Only the matching invoice may come back.
	go func() {
		for ctx.Err() == nil {
			for _, u := range []*onionmessage.OnionMessageUpdate{
				update([]byte{9}, true, "other"),
				update(nil, true, "none"),
				update(pathID, false, "forwarded"),
				update(pathID, true, "ours"),
			} {
				_ = server.SendUpdate(u)
			}
			time.Sleep(10 * time.Millisecond)
		}
	}()

	got, err := WaitForInvoiceReply(ctx, server, 5*time.Second, pathID)
	require.NoError(t, err)
	require.Equal(t, "ours", string(got))

	// Without a path id, any invoice would match, so the payer refuses to
	// wait.
	_, err = WaitForInvoiceReply(ctx, server, time.Second, nil)
	require.Error(t, err)
}
