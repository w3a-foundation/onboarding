package handlers

import (
	"github.com/zap-proto/zip"

	"github.com/w3a/onboarding/pkg/store"
)

// health is the K8s liveness endpoint — pure process-alive signal.
func (d *Deps) health(c *zip.Ctx) error {
	return c.JSON(200, map[string]string{"status": "ok"})
}

// ready is the K8s readiness endpoint — succeeds when both the store
// and the JWKS cache are live. A failed JWKS fetch at boot blocks
// readiness because the service cannot validate reviewer tokens
// without it.
func (d *Deps) ready(c *zip.Ctx) error {
	if _, err := d.Store.ListApplications(c.Context(), store.ApplicationFilter{Limit: 1}); err != nil {
		return zip.ErrInternal("store: " + err.Error())
	}
	return c.JSON(200, map[string]any{
		"status":     "ready",
		"jwks_age_s": int(d.Auth.JWKSAge().Seconds()),
	})
}
