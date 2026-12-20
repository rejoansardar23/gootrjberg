package prod

import (
	"github.com/rejoansardar23/gootrjberg/v9/pkg/prod/auth"
	"github.com/rejoansardar23/gootrjberg/v9/pkg/prod/db"
	"github.com/rejoansardar23/gootrjberg/v9/pkg/prod/f80"
	prodruntime "github.com/rejoansardar23/gootrjberg/v9/pkg/prod/runtime"
)

func init() {
	RegisterFeature("R01-F80", func(
		store *db.DurableStore,
		guard *auth.Guard,
		res *prodruntime.TenantResilience,
		events *prodruntime.EventRing,
		_ []byte,
	) FeatureRoutes {
		h := f80.NewHandler(store, guard, res, events)
		return FeatureRoutes{
			Base:         "f80.DedicatedPath",
			RoadmapAlias: "f80.SlugAliasPath",
			Create:       h.ServeCreate,
			List:         h.ServeList,
			Get:          WithQueryID(h.ServeGet),
			Update:       WithQueryID(h.ServeUpdate),
			Delete:       WithQueryID(h.ServeDelete),
			Events:       WithQueryID(h.ServeEvents),
		}
	})
}
