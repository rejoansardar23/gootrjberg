// Package prod implements the production Gootrjberg feature module.
package prod

import (
	"net/http"
	"sort"
	"sync"

	"github.com/rejoansardar23/gootrjberg/v9/pkg/prod/auth"
	"github.com/rejoansardar23/gootrjberg/v9/pkg/prod/db"
	prodruntime "github.com/rejoansardar23/gootrjberg/v9/pkg/prod/runtime"
)

// FeatureRoutes holds the HTTP handlers exposed by a registered production feature.
type FeatureRoutes struct {
	Base         string
	RoadmapAlias string
	Create       func(http.ResponseWriter, *http.Request)
	List         func(http.ResponseWriter, *http.Request)
	Get          func(http.ResponseWriter, *http.Request, string)
	Update       func(http.ResponseWriter, *http.Request, string)
	Delete       func(http.ResponseWriter, *http.Request, string)
	Events       func(http.ResponseWriter, *http.Request, string)
}

// FeatureFactory builds a feature's routes using the shared production dependencies.
type FeatureFactory func(
	store *db.DurableStore,
	guard *auth.Guard,
	res *prodruntime.TenantResilience,
	events *prodruntime.EventRing,
	signingSecret []byte,
) FeatureRoutes

var (
	featureMu       sync.RWMutex
	featureRegistry = map[string]FeatureFactory{}
)

// RegisterFeature registers a feature factory by its stable ID (for example "R01-F08") during init().
func RegisterFeature(id string, factory FeatureFactory) {
	featureMu.Lock()
	defer featureMu.Unlock()
	featureRegistry[id] = factory
}

func registeredFeatureIDs() []string {
	featureMu.RLock()
	defer featureMu.RUnlock()
	ids := make([]string, 0, len(featureRegistry))
	for id := range featureRegistry {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids
}

func getFeatureFactory(id string) FeatureFactory {
	featureMu.RLock()
	defer featureMu.RUnlock()
	return featureRegistry[id]
}
