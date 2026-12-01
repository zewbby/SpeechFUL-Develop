package authprivacyhttp

import (
	"net/http"

	"github.com/zhubaozhenshuai666-lang/HnuHole/services/api/internal/channels"
)

// Clients without a capability header receive the ten-category representation.
func channelCatalogMode(header http.Header) (legacy bool, err error) {
	if !hasHeader(header, channels.CatalogHeader) {
		return true, nil
	}
	value, err := singleHeader(header, channels.CatalogHeader)
	if err != nil || value != channels.CatalogV2 {
		return false, errMalformed
	}
	return false, nil
}
