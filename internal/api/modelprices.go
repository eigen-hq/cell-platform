package api

import (
	"net/http"

	"github.com/eigen-hq/eigen-platform/internal/modelprices"
)

// getModelPrices is the price list of this release (E-177): the console
// offers it for a model whose price the admin has not set.
func (s *Server) getModelPrices(w http.ResponseWriter, _ *http.Request, _ *Caller) error {
	l, err := modelprices.Get()
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, l)
	return nil
}
