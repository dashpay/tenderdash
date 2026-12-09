package parser

import (
	"bytes"
	"strconv"
	"testing"

	"github.com/cosmos/gogoproto/proto"
	"github.com/stretchr/testify/require"

	"github.com/dashpay/tenderdash/abci/types"
)

func TestParser(t *testing.T) {

	testCases := []struct {
		in       proto.Message
		typeName string
	}{
		{
			in:       types.ToRequestEcho("Some echo request"),
			typeName: "tendermint.abci.Request",
		},
	}

	for i, tc := range testCases {
		t.Run(strconv.Itoa(i), func(t *testing.T) {
			proto, err := proto.Marshal(tc.in)
			require.NoError(t, err)
			in := bytes.NewBuffer(proto)
			parser := NewParser(in)
			parser.LengthDelimeted = false

			out := &bytes.Buffer{}
			parser.Out = out

			err = parser.Parse(tc.typeName)
			require.NoError(t, err, proto)
			t.Log(out.String())
		})
	}
}

// The dump shows the witness fields of a request.
func TestParserShowsWitnesses(t *testing.T) {
	req := types.ToRequestProcessProposal(&types.RequestProcessProposal{
		Txs:              [][]byte{[]byte("tx")},
		Witnesses:        [][]byte{[]byte("witness")},
		WitnessesOmitted: true,
	})
	in := &bytes.Buffer{}
	require.NoError(t, types.WriteMessage(req, in))
	parser := NewParser(in)
	out := &bytes.Buffer{}
	parser.Out = out
	require.NoError(t, parser.Parse("tendermint.abci.Request"))
	require.Contains(t, out.String(), `"witnesses": [`)
	require.Contains(t, out.String(), `"d2l0bmVzcw=="`)
	require.Contains(t, out.String(), `"witnessesOmitted": true`)
}
