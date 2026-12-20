package prod

import (
	"github.com/rejoansardar23/gootrjberg/v9/pkg/prod/auth"
	"github.com/rejoansardar23/gootrjberg/v9/pkg/prod/db"
	"github.com/rejoansardar23/gootrjberg/v9/pkg/prod/f18"
	prodruntime "github.com/rejoansardar23/gootrjberg/v9/pkg/prod/runtime"
)

func init() {
	RegisterFeature("R01-F18", func(
		store *db.DurableStore,
		guard *auth.Guard,
		res *prodruntime.TenantResilience,
		events *prodruntime.EventRing,
		signingSecret []byte,
	) FeatureRoutes {
		h := f18.NewHandler(store, guard, res, events, signingSecret)
		return FeatureRoutes{
			Base:         "/api/v2/gootrjberg/e2ee-vault",
			RoadmapAlias: "/api/v2/gootrjberg/r08-zero-knowledge-e2ee-sensitive-vault-mode",
			Create:       h.ServeCreate,
			List:         h.ServeList,
			Get:          h.ServeGet,
			Update:       h.ServeUpdate,
			Delete:       h.ServeDelete,
			Events:       h.ServeEvents,
		}
	})
}
