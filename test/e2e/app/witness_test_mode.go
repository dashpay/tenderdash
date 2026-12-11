package app

import (
	"context"
	"fmt"

	"github.com/cosmos/gogoproto/proto"

	abci "github.com/dashpay/tenderdash/abci/types"
)

// VerifyWitnessOmissionDeterminism runs ProcessProposal and ExtendVote on three
// fresh instances of an application for the same proposal header:
//  1. with the supplied witnesses,
//  2. with witnesses omitted (WitnessesOmitted: true), and
//  3. with mismatched witnesses of the same count.
//
// It verifies that (1) and (2) produce byte-identical ProcessProposal and
// ExtendVote responses (ADR-D002 D9) and that (3) does not diverge silently
// when witnesses are checked.
func VerifyWitnessOmissionDeterminism(
	ctx context.Context,
	newApp func() (abci.Application, error),
	req abci.RequestProcessProposal,
	extendReq *abci.RequestExtendVote,
	mismatchedWitnesses [][]byte,
) error {
	run := func(r abci.RequestProcessProposal) (*abci.ResponseProcessProposal, *abci.ResponseExtendVote, error) {
		a, err := newApp()
		if err != nil {
			return nil, nil, err
		}
		resp, err := a.ProcessProposal(ctx, &r)
		if err != nil {
			return nil, nil, err
		}
		var ext *abci.ResponseExtendVote
		if extendReq != nil {
			ext, err = a.ExtendVote(ctx, extendReq)
			if err != nil {
				return nil, nil, err
			}
		}
		return resp, ext, nil
	}

	withWitnessResp, withWitnessExt, err := run(req)
	if err != nil {
		return fmt.Errorf("with-witness ProcessProposal failed: %w", err)
	}

	omittedReq := req
	omittedReq.Witnesses = nil
	omittedReq.WitnessesOmitted = true
	omittedResp, omittedExt, err := run(omittedReq)
	if err != nil {
		return fmt.Errorf("omitted-witness ProcessProposal failed: %w", err)
	}

	if !proto.Equal(withWitnessResp, omittedResp) {
		return fmt.Errorf("ProcessProposal response differs between supplied and omitted witnesses")
	}
	if extendReq != nil && !proto.Equal(withWitnessExt, omittedExt) {
		return fmt.Errorf("ExtendVote response differs between supplied and omitted witnesses")
	}

	if len(mismatchedWitnesses) > 0 {
		mismatchedReq := req
		mismatchedReq.Witnesses = mismatchedWitnesses
		mismatchedReq.WitnessesOmitted = false
		mismatchedResp, _, err := run(mismatchedReq)
		if err != nil {
			return fmt.Errorf("mismatched-witness ProcessProposal failed: %w", err)
		}
		if mismatchedResp.Status == abci.ResponseProcessProposal_ACCEPT && !proto.Equal(withWitnessResp, mismatchedResp) {
			return fmt.Errorf("ProcessProposal accepted mismatched witnesses with a divergent response")
		}
	}

	return nil
}
