// Package graphql contains GraphQL schema-related helpers and error handling utilities.
package graphql

import (
	"context"
	"errors"

	"github.com/99designs/gqlgen/graphql"
	"github.com/sirupsen/logrus"
	"github.com/vektah/gqlparser/v2/gqlerror"

	"github.com/teaelephant/TeaElephantMemory/common"
	authPkg "github.com/teaelephant/TeaElephantMemory/internal/auth"
)

// GQLErrorCode provides machine-readable codes for GraphQL errors returned to clients.
type GQLErrorCode int

// Predefined GraphQL error codes for commonly encountered errors.
const (
	ErrQRRecordNotExist GQLErrorCode = iota
	ErrExpiredToken
	ErrInvalidToken
	ErrUserNotFound
	ErrCollectionNotFound
	ErrDeviceNotFound
)

const (
	badUserInputCode = "BAD_USER_INPUT"
	forbiddenCode    = "FORBIDDEN"
	notFoundCode     = "NOT_FOUND"
	unsupportedCode  = "UNSUPPORTED"

	internalErrorCode    = "INTERNAL_SERVER_ERROR"
	internalErrorMessage = "internal server error"

	codeExtension = "code"
)

// domainErrors lists the errors whose messages are written for clients. Anything else is internal.
// A nil code keeps errors that clients have always received without one.
var domainErrors = []struct {
	err  error
	code any
}{
	{common.ErrUnauthorized, "UNAUTHENTICATED"},
	{common.ErrNotAdmin, forbiddenCode},
	{common.ErrTeaRatingIneligible, forbiddenCode},
	{common.ErrCatalogueConflict, "CONFLICT"},
	{common.ErrIdempotencyConflict, "IDEMPOTENCY_CONFLICT"},
	{common.ErrTeaMergePreviewConflict, "PREVIEW_CONFLICT"},
	{common.ErrTeaMergeBlocked, "MERGE_BLOCKED"},
	{common.ErrTeaMergeUnavailable, unsupportedCode},
	{common.ErrTeaRatingsUnavailable, unsupportedCode},
	{common.ErrInvalidTeaMerge, badUserInputCode},
	{common.ErrInvalidTeaRating, badUserInputCode},
	{common.ErrInvalidCatalogueOperation, badUserInputCode},
	{common.ErrInvalidTeaImage, badUserInputCode},
	{common.ErrTeaImageLimit, badUserInputCode},
	{common.ErrTeaImageNotFound, notFoundCode},
	{common.ErrTeaNotFound, notFoundCode},
	{common.ErrTagNotFound, notFoundCode},
	{common.ErrQRRecordNotExist, ErrQRRecordNotExist},
	{common.ErrExpiredToken, ErrExpiredToken},
	{common.ErrInvalidToken, ErrInvalidToken},
	{common.ErrUserNotFound, ErrUserNotFound},
	{common.ErrCollectionNotFound, ErrCollectionNotFound},
	{common.ErrDeviceNotFound, ErrDeviceNotFound},
	{authPkg.ErrAppleAuth, nil},
	{errCatalogueReceiptsUnavailable, nil},
}

// castGQLError converts an error into the form sent to clients. Unrecognized errors can carry
// storage or upstream details, so clients get a generic message and the original is logged.
func castGQLError(ctx context.Context, err error) error {
	// A nested resolver has already decided what the client sees and logged the original.
	var presented *gqlerror.Error
	if errors.As(err, &presented) {
		return presented
	}

	path := graphql.GetPath(ctx)

	extensions, known := domainErrorExtensions(err)
	if !known {
		logrus.WithError(err).WithField("path", path.String()).Error("graphql: internal error")

		return &gqlerror.Error{
			Message:    internalErrorMessage,
			Path:       path,
			Extensions: map[string]any{codeExtension: internalErrorCode},
		}
	}

	return &gqlerror.Error{Message: err.Error(), Path: path, Extensions: extensions}
}

// domainErrorExtensions returns the machine-readable details of a domain error and whether err is one.
func domainErrorExtensions(err error) (map[string]any, bool) {
	for _, known := range domainErrors {
		if !errors.Is(err, known.err) {
			continue
		}

		extensions := map[string]any{}
		if known.code != nil {
			extensions[codeExtension] = known.code
		}

		var conflict *common.CatalogueConflictError
		if errors.As(err, &conflict) {
			extensions["currentRevision"] = conflict.CurrentRevision
		}

		var blocked *common.TeaMergeBlockedError
		if errors.As(err, &blocked) {
			extensions["blockers"] = blocked.Blockers
		}

		return extensions, true
	}

	return nil, false
}
