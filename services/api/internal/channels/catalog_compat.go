package channels

import "context"

const (
	CatalogHeader = "X-Channel-Catalog"
	CatalogV2     = "v2"
)

type legacyCatalogKey struct{}

// WithLegacyCatalog selects the ten-category representation. This context
// value is only a presentation preference and confers no authority.
func WithLegacyCatalog(ctx context.Context) context.Context {
	return context.WithValue(ctx, legacyCatalogKey{}, true)
}

func UsesLegacyCatalog(ctx context.Context) bool {
	legacy, _ := ctx.Value(legacyCatalogKey{}).(bool)
	return legacy
}
