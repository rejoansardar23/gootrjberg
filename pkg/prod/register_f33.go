package prod

import (
	"github.com/rejoansardar23/gootrjberg/v9/pkg/prod/auth"
	"github.com/rejoansardar23/gootrjberg/v9/pkg/prod/db"
	"github.com/rejoansardar23/gootrjberg/v9/pkg/prod/f33"
	prodruntime "github.com/rejoansardar23/gootrjberg/v9/pkg/prod/runtime"
)

func init() {
	RegisterFeature("R01-F33", func(
		store *db.DurableStore,
		guard *auth.Guard,
		res *prodruntime.TenantResilience,
		events *prodruntime.EventRing,
		_ []byte,
	) FeatureRoutes {
		h := f33.NewHandler(store, guard, res, events)
		return FeatureRoutes{
			Base:         "/api/v2/gootrjberg/i18n-pack",
			RoadmapAlias: "/api/v2/gootrjberg/full-i18n-rtl-regional-compliance-pack",
			Create:       h.ServeCreate,
			List:         h.ServeList,
			Get:          h.ServeGet,
			Update:       h.ServeUpdate,
			Delete:       h.ServeDelete,
		}
	})
}
