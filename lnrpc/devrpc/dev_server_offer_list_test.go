//go:build dev
// +build dev

package devrpc

import (
	"context"
	"testing"

	"github.com/lightningnetwork/lnd/offers"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// fakeBolt12Backend serves fixed offers and records the arguments of the
// offer list and disable calls. The embedded interface is nil, so a method
// the fake does not override panics.
type fakeBolt12Backend struct {
	Bolt12Backend

	offers     []*Offer
	afterIndex uint64
	limit      uint32
	disableErr error
	disabled   [32]byte
}

// ListOffers returns the fixed offers and records its arguments.
func (f *fakeBolt12Backend) ListOffers(_ context.Context, afterIndex uint64,
	limit uint32) ([]*Offer, error) {

	f.afterIndex = afterIndex
	f.limit = limit

	return f.offers, nil
}

// DisableOffer records the offer hash and returns disableErr.
func (f *fakeBolt12Backend) DisableOffer(_ context.Context,
	offerHash [32]byte) error {

	f.disabled = offerHash

	return f.disableErr
}

// TestListOffers checks that ListOffers applies the default maximum and
// reports the index of the last offer for the next page.
func TestListOffers(t *testing.T) {
	t.Parallel()

	_, err := (&Server{cfg: &Config{}}).ListOffers(
		t.Context(), &ListOffersRequest{},
	)
	require.Equal(t, codes.FailedPrecondition, status.Code(err))

	backend := &fakeBolt12Backend{}
	server := &Server{cfg: &Config{Bolt12Backend: backend}}

	resp, err := server.ListOffers(t.Context(), &ListOffersRequest{
		IndexOffset: 7,
	})
	require.NoError(t, err)
	require.Empty(t, resp.Offers)
	require.Zero(t, resp.LastIndexOffset)
	require.EqualValues(t, 7, backend.afterIndex)
	require.EqualValues(t, defaultNumMaxOffers, backend.limit)

	backend.offers = []*Offer{{Index: 8}, {Index: 9}}
	resp, err = server.ListOffers(t.Context(), &ListOffersRequest{
		IndexOffset:  7,
		NumMaxOffers: 2,
	})
	require.NoError(t, err)
	require.Len(t, resp.Offers, 2)
	require.EqualValues(t, 9, resp.LastIndexOffset)
	require.EqualValues(t, 2, backend.limit)
}

// TestDisableOffer checks the gRPC code of each DisableOffer result.
func TestDisableOffer(t *testing.T) {
	t.Parallel()

	hash := [32]byte{2}

	tests := []struct {
		name    string
		backend *fakeBolt12Backend
		hash    []byte
		code    codes.Code
	}{
		{
			name: "offers disabled",
			hash: hash[:],
			code: codes.FailedPrecondition,
		},
		{
			name:    "short offer hash",
			backend: &fakeBolt12Backend{},
			hash:    hash[:31],
			code:    codes.InvalidArgument,
		},
		{
			name: "unknown offer",
			backend: &fakeBolt12Backend{
				disableErr: offers.ErrOfferNotFound,
			},
			hash: hash[:],
			code: codes.NotFound,
		},
		{
			name:    "disabled",
			backend: &fakeBolt12Backend{},
			hash:    hash[:],
			code:    codes.OK,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			cfg := &Config{}
			if test.backend != nil {
				cfg.Bolt12Backend = test.backend
			}

			_, err := (&Server{cfg: cfg}).DisableOffer(
				t.Context(), &DisableOfferRequest{
					OfferHash: test.hash,
				},
			)
			require.Equal(t, test.code, status.Code(err))

			if test.code == codes.OK {
				require.Equal(t, hash, test.backend.disabled)
			}
		})
	}
}
