package handler

import (
	"context"
	"errors"
	"net/http"
	"strings"

	"bimasakti-payment-adapter/internal/domain"
)

type contextKey string

const outletContextKey contextKey = "authenticated_outlet"

// OutletAuthenticator resolves a bearer API token to its owning outlet.
type OutletAuthenticator interface {
	GetOutletByToken(ctx context.Context, token string) (domain.Outlet, error)
}

// WithOutlet attaches an authenticated outlet to ctx.
func WithOutlet(ctx context.Context, outlet domain.Outlet) context.Context {
	return context.WithValue(ctx, outletContextKey, outlet)
}

// OutletFromContext extracts the authenticated outlet from ctx.
func OutletFromContext(ctx context.Context) (domain.Outlet, bool) {
	outlet, ok := ctx.Value(outletContextKey).(domain.Outlet)
	return outlet, ok
}

// BearerAuth validates the Authorization: Bearer <token> header and injects
// the owning outlet into the request context before invoking next.
func BearerAuth(auth OutletAuthenticator, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		token, ok := extractBearerToken(r.Header.Get("Authorization"))
		if !ok {
			writeJSON(w, http.StatusUnauthorized, errorResponse{Error: "missing or invalid authorization token"})
			return
		}

		outlet, err := auth.GetOutletByToken(r.Context(), token)
		if err != nil {
			if errors.Is(err, domain.ErrUnauthorized) {
				writeJSON(w, http.StatusUnauthorized, errorResponse{Error: "invalid authorization token"})
				return
			}
			writeJSON(w, http.StatusInternalServerError, errorResponse{Error: "authentication failed"})
			return
		}

		next.ServeHTTP(w, r.WithContext(WithOutlet(r.Context(), outlet)))
	})
}

func extractBearerToken(header string) (string, bool) {
	parts := strings.Fields(strings.TrimSpace(header))
	if len(parts) != 2 || !strings.EqualFold(parts[0], "Bearer") {
		return "", false
	}
	if parts[1] == "" {
		return "", false
	}
	return parts[1], true
}

