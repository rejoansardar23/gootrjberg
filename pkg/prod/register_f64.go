package prod

import (
	"github.com/rejoansardar23/gootrjberg/v9/pkg/prod/auth"
	"github.com/rejoansardar23/gootrjberg/v9/pkg/prod/db"
	"github.com/rejoansardar23/gootrjberg/v9/pkg/prod/f64"
	prodruntime "github.com/rejoansardar23/gootrjberg/v9/pkg/prod/runtime"
)

func init() {
	RegisterFeature("R01-F64", func(
		store *db.DurableStore,
		guard *auth.Guard,
		res *prodruntime.TenantResilience,
		events *prodruntime.EventRing,
		_ []byte,
	) FeatureRoutes {
		h := f64.NewHandler(store, guard, res, events)
		return FeatureRoutes{
			Base:         "/api/v2/gootrjberg/thermal-zpl",
			RoadmapAlias: "/api/v2/gootrjberg/thermal-label-zpl-epl-manifest-hybrid-output",
			Create:       h.ServeCreate,
			List:         h.ServeList,
			Get:          h.ServeGet,
			Update:       h.ServeUpdate,
			Delete:       h.ServeDelete,
		}
	})
}
