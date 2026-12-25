package graphql

import (
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestMissingRecordsAreReportedAsNotFoundInsteadOfInternalFailure(t *testing.T) {
	f := newRoleFixture(t)
	missing := map[string]any{"id": uuid.NewString()}

	for _, test := range []struct {
		operation string
		message   string
		code      any
	}{
		{`mutation($id:ID!) { addRecordsToCollection(id:$id,records:[]) { id } }`, collectionNotFoundMessage, float64(4)},
		{`mutation($id:ID!) { deleteRecordsFromCollection(id:$id,records:[]) { id } }`, collectionNotFoundMessage, float64(4)},
		{`query($id:ID!) { tag(id:$id) { id } }`, tagNotFoundMessage, "NOT_FOUND"},
	} {
		reply := imageGraphQLCall(t, f.server, f.ownerToken, test.operation, missing)
		require.Len(t, reply.Errors, 1)
		require.Equal(t, test.message, reply.Errors[0].Message)
		require.Equal(t, test.code, reply.Errors[0].Extensions[codeExtension])
	}
}
