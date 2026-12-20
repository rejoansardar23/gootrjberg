package prod

import (
	"github.com/rejoansardar23/gootrjberg/v9/pkg/prod/auth"
	"github.com/rejoansardar23/gootrjberg/v9/pkg/prod/db"
	"github.com/rejoansardar23/gootrjberg/v9/pkg/prod/f16"
	prodruntime "github.com/rejoansardar23/gootrjberg/v9/pkg/prod/runtime"
)

func init() {
	RegisterFeature("R01-F16", func(
		store *db.DurableStore,
		guard *auth.Guard,
		res *prodruntime.TenantResilience,
		events *prodruntime.EventRing,
		_ []byte,
	) FeatureRoutes {
		h := f16.NewHandler(store, guard, res, events)
		return FeatureRoutes{
			Base:         "/api/v2/gootrjberg/sdk-keys",
			RoadmapAlias: "/api/v2/gootrjberg/frozen-v1-0-openapi-grpc-typed-client-sdks",
			Create:       h.ServeCreate,
			List:         h.ServeList,
			Get:          WithPathID(h.ServeGet),
			Update:       WithPathID(h.ServeUpdate),
			Delete:       WithPathID(h.ServeDelete),
		}
	})
}
