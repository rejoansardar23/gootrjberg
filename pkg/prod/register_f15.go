package prod

import (
	"github.com/rejoansardar23/gootrjberg/v9/pkg/prod/auth"
	"github.com/rejoansardar23/gootrjberg/v9/pkg/prod/db"
	"github.com/rejoansardar23/gootrjberg/v9/pkg/prod/f15"
	prodruntime "github.com/rejoansardar23/gootrjberg/v9/pkg/prod/runtime"
)

func init() {
	RegisterFeature("R01-F15", func(
		store *db.DurableStore,
		guard *auth.Guard,
		res *prodruntime.TenantResilience,
		events *prodruntime.EventRing,
		_ []byte,
	) FeatureRoutes {
		h := f15.NewHandler(store, guard, res, events)
		return FeatureRoutes{
			Base:         "/api/v2/gootrjberg/ci-suite",
			RoadmapAlias: "/api/v2/gootrjberg/automated-contract-load-regression-ci-suite",
			Create:       h.ServeCreate,
			List:         h.ServeList,
			Get:          WithPathID(h.ServeGet),
			Update:       WithPathID(h.ServeUpdate),
			Delete:       WithPathID(h.ServeDelete),
		}
	})
}
