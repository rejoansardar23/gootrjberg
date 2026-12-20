package prod

import (
	"github.com/rejoansardar23/gootrjberg/v9/pkg/prod/auth"
	"github.com/rejoansardar23/gootrjberg/v9/pkg/prod/db"
	"github.com/rejoansardar23/gootrjberg/v9/pkg/prod/f10"
	prodruntime "github.com/rejoansardar23/gootrjberg/v9/pkg/prod/runtime"
)

func init() {
	RegisterFeature("R01-F10", func(
		store *db.DurableStore,
		guard *auth.Guard,
		res *prodruntime.TenantResilience,
		events *prodruntime.EventRing,
		_ []byte,
	) FeatureRoutes {
		h := f10.NewHandler(store, guard, res, events)
		return FeatureRoutes{
			Base:         "/api/v2/gootrjberg/ai-router",
			RoadmapAlias: "/api/v2/gootrjberg/r38-unified-ai-router-dlp-guardrails",
			Create:       h.ServeCreate,
			List:         h.ServeList,
			Get:          h.ServeGet,
			Update:       h.ServeUpdate,
			Delete:       h.ServeDelete,
		}
	})
}
