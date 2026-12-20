package prod

import (
	"github.com/rejoansardar23/gootrjberg/v9/pkg/prod/auth"
	"github.com/rejoansardar23/gootrjberg/v9/pkg/prod/db"
	"github.com/rejoansardar23/gootrjberg/v9/pkg/prod/f79"
	prodruntime "github.com/rejoansardar23/gootrjberg/v9/pkg/prod/runtime"
)

func init() {
	RegisterFeature("R01-F79", func(
		store *db.DurableStore,
		guard *auth.Guard,
		res *prodruntime.TenantResilience,
		events *prodruntime.EventRing,
		_ []byte,
	) FeatureRoutes {
		h := f79.NewHandler(store, guard, res, events)
		return FeatureRoutes{
			Base:         "f79.DedicatedPath",
			RoadmapAlias: "f79.SlugAliasPath",
			Create:       h.ServeCreate,
			List:         h.ServeList,
			Get:          WithQueryID(h.ServeGet),
			Update:       WithQueryID(h.ServeUpdate),
			Delete:       WithQueryID(h.ServeDelete),
			Events:       WithQueryID(h.ServeEvents),
		}
	})
}
