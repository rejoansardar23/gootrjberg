package prod

import (
	"github.com/rejoansardar23/gootrjberg/v9/pkg/prod/auth"
	"github.com/rejoansardar23/gootrjberg/v9/pkg/prod/db"
	"github.com/rejoansardar23/gootrjberg/v9/pkg/prod/f17"
	prodruntime "github.com/rejoansardar23/gootrjberg/v9/pkg/prod/runtime"
)

func init() {
	RegisterFeature("R01-F17", func(
		store *db.DurableStore,
		guard *auth.Guard,
		res *prodruntime.TenantResilience,
		events *prodruntime.EventRing,
		_ []byte,
	) FeatureRoutes {
		h := f17.NewHandler(store, guard, res, events)
		return FeatureRoutes{
			Base:         "/api/v2/gootrjberg/storage-partitions",
			RoadmapAlias: "/api/v2/gootrjberg/postgres-object-store-partitioning-backup",
			Create:       h.ServeCreate,
			List:         h.ServeList,
			Get:          WithPathID(h.ServeGet),
			Update:       WithPathID(h.ServeUpdate),
			Delete:       WithPathID(h.ServeDelete),
		}
	})
}
