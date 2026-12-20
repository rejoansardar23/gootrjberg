package prod

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"github.com/labstack/echo/v5"
	flag "github.com/spf13/pflag"

	"github.com/rejoansardar23/gootrjberg/v9/pkg/gotenberg"
	"github.com/rejoansardar23/gootrjberg/v9/pkg/modules/api"
	"github.com/rejoansardar23/gootrjberg/v9/pkg/prod/auth"
	"github.com/rejoansardar23/gootrjberg/v9/pkg/prod/db"
	prodruntime "github.com/rejoansardar23/gootrjberg/v9/pkg/prod/runtime"
	"github.com/rejoansardar23/gootrjberg/v9/pkg/prod/ui"
)

func init() {
	gotenberg.MustRegisterModule(new(Module))
}

// Module registers the Gootrjberg production suite foundation and all self-registered feature modules.
type Module struct {
	stateFile     string
	seedKeys      string
	signingSecret []byte

	store  *db.DurableStore
	guard  *auth.Guard
	res    *prodruntime.TenantResilience
	events *prodruntime.EventRing

	features []FeatureRoutes
}

// Descriptor returns the Gotenberg v9 module descriptor.
func (m *Module) Descriptor() gotenberg.ModuleDescriptor {
	return gotenberg.ModuleDescriptor{
		ID: "prod_suite",
		FlagSet: func() *flag.FlagSet {
			fs := flag.NewFlagSet("prod_suite", flag.ExitOnError)
			fs.String("prod-suite-state-file", filepath.Join(os.TempDir(), "gootrjberg-prod-suite.json"), "Path to durable 0600 prod suite state store")
			fs.String("prod-suite-api-keys", "", "Comma-separated tenant:actor:roles=rawkey entries seeded into durable prod_api_keys")
			return fs
		}(),
		New: func() gotenberg.Module { return new(Module) },
	}
}

// Provision initializes durable storage, validated env signing secret, centralized auth guard, and registered features.
func (m *Module) Provision(ctx *gotenberg.Context) error {
	flags := ctx.ParsedFlags()
	m.stateFile = flags.MustString("prod-suite-state-file")
	m.seedKeys = flags.MustString("prod-suite-api-keys")

	secret, err := auth.LoadSigningSecretFromEnv()
	if err != nil {
		raw := make([]byte, 32)
		if _, rErr := rand.Read(raw); rErr != nil {
			return fmt.Errorf("generate ephemeral signing secret: %w", rErr)
		}
		secret = []byte(hex.EncodeToString(raw))
	}

	return m.initWith(m.stateFile, secret, m.seedKeys)
}

// NewSuite constructs a wired Module directly for tests or custom embedding.
func NewSuite(stateFile string, signingSecret []byte, seedKeys string) (*Module, error) {
	m := new(Module)
	if err := m.initWith(stateFile, signingSecret, seedKeys); err != nil {
		return nil, err
	}
	return m, nil
}

func (m *Module) initWith(stateFile string, signingSecret []byte, seedKeys string) error {
	store, err := db.OpenDurableStore(stateFile, nil)
	if err != nil {
		return fmt.Errorf("open prod durable store: %w", err)
	}
	guard, err := auth.NewGuard(store, signingSecret)
	if err != nil {
		return fmt.Errorf("init prod auth guard: %w", err)
	}
	if err := seedAPIKeys(context.Background(), store, seedKeys); err != nil {
		return err
	}
	m.store = store
	m.guard = guard
	m.signingSecret = signingSecret
	m.res = prodruntime.NewTenantResilience(50, 100)
	m.events = prodruntime.NewEventRing()

	ids := registeredFeatureIDs()
	m.features = make([]FeatureRoutes, 0, len(ids))
	for _, id := range ids {
		factory := getFeatureFactory(id)
		if factory != nil {
			m.features = append(m.features, factory(m.store, m.guard, m.res, m.events, m.signingSecret))
		}
	}
	return nil
}

// Store exposes the durable repository store for test assertions and diagnostics.
func (m *Module) Store() *db.DurableStore {
	return m.store
}

// Resilience exposes the per-tenant resilience controller for diagnostics.
func (m *Module) Resilience() *prodruntime.TenantResilience {
	return m.res
}

// Validate checks module invariants.
func (m *Module) Validate() error {
	if m.store == nil || m.guard == nil {
		return fmt.Errorf("prod_suite module not provisioned")
	}
	return nil
}

// Routes returns the mounted /studio/prod UI plus all self-registered feature routes.
// Every api.Route.Path is 100% unique to satisfy Gotenberg v9 api.Validate().
func (m *Module) Routes() ([]api.Route, error) {
	routes := make([]api.Route, 0, 1+len(m.features)*7)
	routes = append(routes, api.Route{
		Method: http.MethodGet,
		Path:   "/studio/prod",
		Handler: func(c *echo.Context) error {
			ui.ServeStudio(c.Response(), c.Request())
			return nil
		},
	})
	for _, feat := range m.features {
		routes = append(routes, m.crudRoutes(
			feat.Base,
			feat.RoadmapAlias,
			feat.Create,
			feat.List,
			feat.Get,
			feat.Update,
			feat.Delete,
			feat.Events,
		)...)
	}
	return routes, nil
}

func (m *Module) crudRoutes(
	base string,
	roadmapAlias string,
	createFn func(http.ResponseWriter, *http.Request),
	listFn func(http.ResponseWriter, *http.Request),
	getFn func(http.ResponseWriter, *http.Request, string),
	updateFn func(http.ResponseWriter, *http.Request, string),
	deleteFn func(http.ResponseWriter, *http.Request, string),
	eventsFn func(http.ResponseWriter, *http.Request, string),
) []api.Route {
	out := []api.Route{
		{
			Method: http.MethodPost,
			Path:   base,
			Handler: func(c *echo.Context) error {
				createFn(c.Response(), c.Request())
				return nil
			},
		},
		{
			Method: http.MethodPost,
			Path:   roadmapAlias,
			Handler: func(c *echo.Context) error {
				createFn(c.Response(), c.Request())
				return nil
			},
		},
		{
			Method: http.MethodGet,
			Path:   base + "/list",
			Handler: func(c *echo.Context) error {
				listFn(c.Response(), c.Request())
				return nil
			},
		},
		{
			Method: http.MethodGet,
			Path:   base + "/item/:id",
			Handler: func(c *echo.Context) error {
				getFn(c.Response(), c.Request(), c.Param("id"))
				return nil
			},
		},
		{
			Method: http.MethodPut,
			Path:   base + "/update/:id",
			Handler: func(c *echo.Context) error {
				updateFn(c.Response(), c.Request(), c.Param("id"))
				return nil
			},
		},
		{
			Method: http.MethodDelete,
			Path:   base + "/delete/:id",
			Handler: func(c *echo.Context) error {
				deleteFn(c.Response(), c.Request(), c.Param("id"))
				return nil
			},
		},
	}
	if eventsFn != nil {
		out = append(out, api.Route{
			Method: http.MethodGet,
			Path:   base + "/events/:id",
			Handler: func(c *echo.Context) error {
				eventsFn(c.Response(), c.Request(), c.Param("id"))
				return nil
			},
		})
	}
	return out
}

func seedAPIKeys(ctx context.Context, store *db.DurableStore, spec string) error {
	trimmed := strings.TrimSpace(spec)
	if trimmed == "" {
		return nil
	}
	for i, part := range strings.Split(trimmed, ",") {
		entry := strings.TrimSpace(part)
		if entry == "" {
			continue
		}
		kv := strings.SplitN(entry, "=", 2)
		if len(kv) != 2 {
			return fmt.Errorf("invalid prod-suite-api-keys entry %d", i)
		}
		meta := strings.Split(kv[0], ":")
		if len(meta) != 3 {
			return fmt.Errorf("invalid prod-suite-api-keys metadata %q (expected tenant:actor:roles)", kv[0])
		}
		roles := strings.Split(meta[2], "|")
		if err := store.UpsertAPIKey(ctx, db.APIKeyRecord{
			ID:         fmt.Sprintf("seed-%d", i),
			TenantID:   strings.TrimSpace(meta[0]),
			ActorID:    strings.TrimSpace(meta[1]),
			LookupHash: db.HashAPIKey(strings.TrimSpace(kv[1])),
			Roles:      roles,
		}); err != nil {
			return fmt.Errorf("seed api key %d: %w", i, err)
		}
	}
	return nil
}

// WithPathID adapts a Go 1.22+ PathValue("id") handler to the Module crudRoutes signature.
func WithPathID(fn http.HandlerFunc) func(http.ResponseWriter, *http.Request, string) {
	return func(w http.ResponseWriter, r *http.Request, id string) {
		r.SetPathValue("id", id)
		fn(w, r)
	}
}

// WithQueryID adapts a query-param "id" handler to the Module crudRoutes signature.
func WithQueryID(fn func(http.ResponseWriter, *http.Request)) func(http.ResponseWriter, *http.Request, string) {
	return func(w http.ResponseWriter, r *http.Request, id string) {
		if id != "" && r.URL.Query().Get("id") == "" {
			q := r.URL.Query()
			q.Set("id", id)
			r.URL.RawQuery = q.Encode()
		}
		fn(w, r)
	}
}

var (
	_ gotenberg.Module      = (*Module)(nil)
	_ gotenberg.Provisioner = (*Module)(nil)
	_ gotenberg.Validator   = (*Module)(nil)
	_ api.Router            = (*Module)(nil)
)
