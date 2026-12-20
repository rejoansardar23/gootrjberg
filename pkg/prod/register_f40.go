package prod

import (
	"github.com/rejoansardar23/gootrjberg/v9/pkg/prod/auth"
	"github.com/rejoansardar23/gootrjberg/v9/pkg/prod/db"
	"github.com/rejoansardar23/gootrjberg/v9/pkg/prod/f40"
	prodruntime "github.com/rejoansardar23/gootrjberg/v9/pkg/prod/runtime"
)

func init() {
	RegisterFeature("R01-F40", func(
		store *db.DurableStore,
		guard *auth.Guard,
		res *prodruntime.TenantResilience,
		events *prodruntime.EventRing,
		_ []byte,
	) FeatureRoutes {
		h := f40.NewHandler(store, guard, res, events)
		return FeatureRoutes{
			Base:         "/api/v2/gootrjberg/platform-integration",
			RoadmapAlias: "/api/v2/gootrjberg/final-platform-integration",
			Create:       h.ServeCreate,
			List:         h.ServeList,
			Get:          h.ServeGet,
			Update:       h.ServeUpdate,
			Delete:       h.ServeDelete,
			Events:       h.ServeEvents,
		}
	})
}
