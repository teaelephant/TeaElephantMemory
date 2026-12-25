package graphql

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"testing"

	"github.com/99designs/gqlgen/graphql/handler"
	"github.com/google/uuid"
	"github.com/sirupsen/logrus"
	logrustest "github.com/sirupsen/logrus/hooks/test"
	"github.com/stretchr/testify/require"
	"github.com/vektah/gqlparser/v2/gqlerror"

	"github.com/teaelephant/TeaElephantMemory/common"
	authPkg "github.com/teaelephant/TeaElephantMemory/internal/auth"
	"github.com/teaelephant/TeaElephantMemory/internal/expiration"
	"github.com/teaelephant/TeaElephantMemory/internal/managers/collection"
	"github.com/teaelephant/TeaElephantMemory/internal/managers/notification"
	"github.com/teaelephant/TeaElephantMemory/internal/managers/qr"
	"github.com/teaelephant/TeaElephantMemory/internal/managers/tag"
	"github.com/teaelephant/TeaElephantMemory/internal/managers/tea"
	"github.com/teaelephant/TeaElephantMemory/internal/teaimages"
	gqlCommon "github.com/teaelephant/TeaElephantMemory/pkg/api/v2/common"
	"github.com/teaelephant/TeaElephantMemory/pkg/api/v2/graphql/generated"
	model "github.com/teaelephant/TeaElephantMemory/pkg/api/v2/models"
	pgadapter "github.com/teaelephant/TeaElephantMemory/pkg/pg"
)

const (
	maskedErrorMessage     = "internal server error"
	maskedErrorExtensions  = `{"code":"INTERNAL_SERVER_ERROR"}`
	badUserInputExtensions = `{"code":"BAD_USER_INPUT"}`
	forbiddenExtensions    = `{"code":"FORBIDDEN"}`
	notFoundExtensions     = `{"code":"NOT_FOUND"}`
	unsupportedExtensions  = `{"code":"UNSUPPORTED"}`
	missingQRExtensions    = `{"code":0}`
	missingUserExtensions  = `{"code":3}`

	userNotFoundMessage       = "user not found"
	collectionNotFoundMessage = "collection not found"
	tagNotFoundMessage        = "initial tea tag not found"

	outageDatabaseUser = "outage_user"
	outageDatabaseName = "outage_database"
	outageRecordID     = "11111111-1111-1111-1111-111111111111"
)

var errOutage = errors.New("failed to connect to `user=outage_user database=outage_database`")

func TestKnownDomainErrorsKeepMessageAndExtensions(t *testing.T) {
	t.Parallel()

	for _, test := range []struct {
		err        error
		message    string
		extensions string
	}{
		{common.ErrQRRecordNotExist, "qr record not exist", missingQRExtensions},
		{common.ErrExpiredToken, "token already expired", `{"code":1}`},
		{common.ErrInvalidToken, "token invalid", `{"code":2}`},
		{common.ErrUserNotFound, userNotFoundMessage, missingUserExtensions},
		{common.ErrCollectionNotFound, collectionNotFoundMessage, `{"code":4}`},
		{common.ErrDeviceNotFound, "device not found", `{"code":5}`},
		{common.ErrUnauthorized, "unauthenticated", `{"code":"UNAUTHENTICATED"}`},
		{common.ErrNotAdmin, "forbidden: admin required", forbiddenExtensions},
		{common.ErrTeaRatingIneligible, "add this Tea to one of your collections before setting a rating", forbiddenExtensions},
		{
			&common.CatalogueConflictError{CurrentRevision: "7"},
			"catalog changed; read its current revision before editing", `{"code":"CONFLICT","currentRevision":"7"}`,
		},
		{common.ErrIdempotencyConflict, "idempotency key was already used for a different operation", `{"code":"IDEMPOTENCY_CONFLICT"}`},
		{common.ErrTeaMergePreviewConflict, "Tea merge preview changed; review a new preview before committing", `{"code":"PREVIEW_CONFLICT"}`},
		{
			&common.TeaMergeBlockedError{Blockers: []string{"IMAGE_LIMIT"}},
			"Tea merge is blocked; no records were changed", `{"code":"MERGE_BLOCKED","blockers":["IMAGE_LIMIT"]}`,
		},
		{common.ErrTeaMergeUnavailable, "Tea merge migration is not installed", unsupportedExtensions},
		{common.ErrTeaRatingsUnavailable, "Tea ratings are unavailable", unsupportedExtensions},
		{
			common.ErrInvalidTeaMerge,
			"Tea merge requires distinct nonzero Tea IDs, positive revisions, a preview token and an idempotency key", badUserInputExtensions,
		},
		{common.ErrInvalidTeaRating, "Tea rating must be an integer from 1 to 5", badUserInputExtensions},
		{
			fmt.Errorf("validate catalog operation: %w", common.ErrInvalidCatalogueOperation),
			"validate catalog operation: expectedRevision must be a positive revision and idempotencyKey must be a nonzero UUID", badUserInputExtensions,
		},
		{common.ErrInvalidTeaImage, "image must be a valid JPEG or PNG within the image limits", badUserInputExtensions},
		{common.ErrTeaImageLimit, "a tea can have at most 10 images", badUserInputExtensions},
		{common.ErrTeaImageNotFound, "image does not belong to this tea", notFoundExtensions},
		{common.ErrTeaNotFound, "tea not found", notFoundExtensions},
		{common.ErrTagNotFound, tagNotFoundMessage, notFoundExtensions},
		{errCatalogueReceiptsUnavailable, "catalog operation receipts unavailable", `{}`},
	} {
		t.Run(test.message, func(t *testing.T) {
			t.Parallel()

			requirePresentedError(t, castGQLError(t.Context(), test.err), test.message, test.extensions)
		})
	}
}

func TestWrappedNumericDomainErrorKeepsMessageAndCode(t *testing.T) {
	t.Parallel()

	err := fmt.Errorf("refresh cached recommendation label: %w", common.ErrQRRecordNotExist)

	requirePresentedError(t, castGQLError(t.Context(), err), "refresh cached recommendation label: qr record not exist", missingQRExtensions)
}

func TestErrorCastByNestedResolverIsNotChangedAgain(t *testing.T) {
	t.Parallel()

	nested := fmt.Errorf("read nested field: %w", castGQLError(t.Context(), common.ErrUserNotFound))

	requirePresentedError(t, castGQLError(t.Context(), nested), userNotFoundMessage, missingUserExtensions)
}

//nolint:paralleltest // The hook observes the process-wide logger.
func TestUnknownErrorIsHiddenFromClientsAndLogged(t *testing.T) {
	hook := logrustest.NewGlobal()

	t.Cleanup(func() { logrus.StandardLogger().ReplaceHooks(make(logrus.LevelHooks)) })

	err := fmt.Errorf("catalog storage: %w", errOutage)

	requirePresentedError(t, castGQLError(t.Context(), err), maskedErrorMessage, maskedErrorExtensions)

	entry := hook.LastEntry()
	require.NotNil(t, entry, "operators must still see the original error")
	require.Equal(t, logrus.ErrorLevel, entry.Level)
	require.Equal(t, err, entry.Data[logrus.ErrorKey])
}

func requirePresentedError(t *testing.T, err error, message, extensions string) {
	t.Helper()

	var presented *gqlerror.Error

	require.ErrorAs(t, err, &presented)
	require.Equal(t, message, presented.Message)

	actual, marshalErr := json.Marshal(presented.Extensions)
	require.NoError(t, marshalErr)
	require.JSONEq(t, extensions, string(actual))
}

// outageCollections lists one collection so that its nested records are resolved against the unreachable database.
type outageCollections struct{ collectionManager }

func (outageCollections) List(_ context.Context, userID uuid.UUID) ([]*model.Collection, error) {
	return []*model.Collection{{ID: gqlCommon.ID(uuid.MustParse(outageRecordID)), UserID: gqlCommon.ID(userID), Name: "Kitchen"}}, nil
}

// outageAppleAuth stands in for Apple's service; the sign-in result still reaches the real device storage.
type outageAppleAuth struct{ err error }

func (a outageAppleAuth) Auth(context.Context, string) (*common.Session, error) {
	if a.err != nil {
		return nil, a.err
	}

	return &common.Session{JWT: "issued", User: &common.User{ID: uuid.MustParse(outageRecordID)}}, nil
}

type outageFixture struct {
	resolver   *Resolver
	server     *handler.Server
	userToken  string
	adminToken string
}

// newOutageFixture wires the production managers to a database address that refuses connections.
func newOutageFixture(t *testing.T) outageFixture {
	t.Helper()

	db, err := sql.Open(testPGDriver, "postgres://"+outageDatabaseUser+"@127.0.0.1:1/"+outageDatabaseName)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })

	log := logrus.NewEntry(logrus.New())
	store := pgadapter.NewDB(db, log)
	teaManager := tea.NewManager(store)
	resolver := NewResolver(log, teaManager, qr.NewManager(store), tag.NewManager(store, teaManager, log),
		outageCollections{collection.NewManager(store)}, outageAppleAuth{}, nil, notification.NewManager(store),
		expiration.NewAlerter(nil, store, log), nil, mergeWeather{}, nil, teaimages.NewService(store))
	resolver.SetCatalogueStore(store)

	auth, userTokens, adminToken := imageTestAuthUsers(t, nil, uuid.MustParse(outageRecordID))
	server := handler.NewDefaultServer(generated.NewExecutableSchema(generated.Config{Resolvers: resolver}))
	server.Use(auth.Middleware())

	return outageFixture{resolver: resolver, server: server, userToken: userTokens[0], adminToken: adminToken}
}

func TestDatabaseOutageIsHiddenFromEveryCaller(t *testing.T) {
	t.Parallel()

	f := newOutageFixture(t)
	image := imageFixtureBase64(t)

	const (
		id  = `"` + outageRecordID + `"`
		tea = `{name:"Tea",type:tea,description:""}`
	)

	for role, operations := range map[string][]string{
		"": {
			`query { teas { id } }`,
			`query { tea(id:` + id + `) { id } }`,
			`query { qrRecord(id:` + id + `) { id } }`,
			`query { tag(id:` + id + `) { id } }`,
			`query { tagsCategories { id } }`,
			`mutation { authApple(appleCode:"code",deviceID:` + id + `) { token } }`,
		},
		f.userToken: {
			`query { collections { records { id } } }`,
			`query { me { notifications { type } } }`,
			`query { teaOfTheDay { date } }`,
			`mutation { newTea(tea:` + tea + `) { id } }`,
			`mutation { addTeaImage(teaID:` + id + `,imageBase64:"` + image + `") { id } }`,
			`mutation { setTeaRating(teaID:` + id + `,rating:5) { count } }`,
			`mutation { clearTeaRating(teaID:` + id + `) { count } }`,
			`mutation { createCollection(name:"Shelf") { id } }`,
			`mutation { addRecordsToCollection(id:` + id + `,records:[` + id + `]) { id } }`,
			`mutation { deleteRecordsFromCollection(id:` + id + `,records:[` + id + `]) { id } }`,
			`mutation { deleteCollection(id:` + id + `) }`,
			`mutation { registerDeviceToken(deviceID:` + id + `,deviceToken:"token") }`,
			`mutation { send }`,
			`mutation { teaRecommendation(collectionID:` + id + `,feelings:"calm") }`,
		},
		f.adminToken: {
			`query { editorCapabilities { protocolVersion } }`,
			`query { editorOperationReceipt(idempotencyKey:` + id + `) { operation } }`,
			`query { previewTeaMerge(sourceTeaID:` + id + `,targetTeaID:"22222222-2222-2222-2222-222222222222") { previewToken } }`,
			`mutation { updateTea(id:` + id + `,tea:` + tea + `) { id } }`,
			`mutation { deleteTea(id:` + id + `) }`,
			`mutation { createTagCategory(name:"Aroma") { id } }`,
			`mutation { deleteTag(id:` + id + `) }`,
		},
	} {
		for _, operation := range operations {
			t.Run(operation[:min(len(operation), 60)], func(t *testing.T) {
				t.Parallel()

				reply := imageGraphQLCall(t, f.server, role, operation, nil)
				require.Len(t, reply.Errors, 1)
				require.Equal(t, maskedErrorMessage, reply.Errors[0].Message)
				require.Equal(t, map[string]any{codeExtension: "INTERNAL_SERVER_ERROR"}, reply.Errors[0].Extensions)
			})
		}
	}
}

func TestInvalidInputStillExplainsTheProblem(t *testing.T) {
	t.Parallel()

	reply := imageGraphQLCall(t, newOutageFixture(t).server, "", `query { tea(id:"not-a-uuid") { id } }`, nil)
	require.Len(t, reply.Errors, 1)
	require.Equal(t, "parse uuid: invalid UUID length: 10", reply.Errors[0].Message)
}

// failingTagSubscriptions reports the storage failure that a persistent subscription backend could return.
type failingTagSubscriptions struct{ tagManager }

func (failingTagSubscriptions) SubscribeOnUpdateCategory(context.Context) (<-chan *model.TagCategory, error) {
	return nil, errOutage
}

func (failingTagSubscriptions) SubscribeOnDeleteCategory(context.Context) (<-chan gqlCommon.ID, error) {
	return nil, errOutage
}

func TestTagCategorySubscriptionFailuresAreHidden(t *testing.T) {
	t.Parallel()

	subscription := NewResolver(nil, nil, nil, failingTagSubscriptions{}, nil, nil, nil, nil, nil, nil, nil, nil).Subscription()

	_, err := subscription.OnUpdateTagCategory(t.Context())
	requirePresentedError(t, err, maskedErrorMessage, maskedErrorExtensions)

	_, err = subscription.OnDeleteTagCategory(t.Context())
	requirePresentedError(t, err, maskedErrorMessage, maskedErrorExtensions)
}

func TestAppleSignInDistinguishesRejectionFromInternalFailure(t *testing.T) {
	t.Parallel()

	rejected := fmt.Errorf("%w: %s", authPkg.ErrAppleAuth, "The code has expired or has been revoked.")

	for _, test := range []struct {
		err                 error
		message, extensions string
	}{
		{rejected, "apple authentication failed: The code has expired or has been revoked.", `{}`},
		{fmt.Errorf("get or create user: %w", errOutage), maskedErrorMessage, maskedErrorExtensions},
	} {
		resolver := NewResolver(nil, nil, nil, nil, nil, outageAppleAuth{err: test.err}, nil, nil, nil, nil, nil, nil)

		_, err := resolver.Mutation().AuthApple(t.Context(), "code", gqlCommon.ID(uuid.New()))
		requirePresentedError(t, err, test.message, test.extensions)
	}
}
