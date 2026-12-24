package provider

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/client-go/informers"
	clientset "k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/cache"

	"github.com/stacklok/mecatl/engine/port"
)

const (
	templatesDataKey = "templates.yaml"
	historyDataKey   = "lifetime.json"
)

var catalogSyncTimeout = 30 * time.Second

// TemplateWatch keeps Profiles equal to the last valid catalog ConfigMap.
type TemplateWatch struct {
	profiles    *Profiles
	diagnostics port.Diagnostics
	mu          sync.Mutex
	lastErr     error
	changed     func(context.Context)
}

// WatchTemplateConfigMap loads the catalog through an informer on the named
// ConfigMap and swaps in every later valid revision until ctx ends. Startup
// fails when the ConfigMap is missing or invalid; afterwards an invalid or
// deleted ConfigMap keeps the last snapshot.
func WatchTemplateConfigMap(
	ctx context.Context,
	kube clientset.Interface,
	namespace string,
	name string,
	diagnostics port.Diagnostics,
) (*TemplateWatch, error) {
	if diagnostics == nil {
		diagnostics = port.NopDiagnostics{}
	}
	w := &TemplateWatch{profiles: &Profiles{}, diagnostics: diagnostics}
	factory := informers.NewSharedInformerFactoryWithOptions(
		kube,
		0,
		informers.WithNamespace(namespace),
		informers.WithTweakListOptions(func(options *metav1.ListOptions) {
			options.FieldSelector = fields.OneTermEqualSelector("metadata.name", name).String()
		}),
	)
	informer := factory.Core().V1().ConfigMaps().Informer()
	registration, err := informer.AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc:    func(obj any) { w.observe(ctx, obj) },
		UpdateFunc: func(_, next any) { w.observe(ctx, next) },
		DeleteFunc: func(any) {
			diagnostics.Log(
				ctx,
				port.LevelWarn,
				"execution template catalog deleted; keeping the last snapshot",
			)
		},
	})
	if err != nil {
		return nil, fmt.Errorf("watch execution templates: %w", err)
	}
	factory.Start(ctx.Done())
	syncCtx, stop := context.WithTimeout(ctx, catalogSyncTimeout)
	defer stop()
	if !cache.WaitForCacheSync(syncCtx.Done(), registration.HasSynced) {
		return nil, errors.New("execution templates ConfigMap watch failed to sync")
	}
	if w.profiles.catalog.Load() == nil {
		w.mu.Lock()
		defer w.mu.Unlock()
		if w.lastErr != nil {
			return nil, w.lastErr
		}
		return nil, fmt.Errorf("execution templates ConfigMap %q not found", name)
	}
	return w, nil
}

// Profiles returns the live registry shared by the store and reconciler.
func (w *TemplateWatch) Profiles() *Profiles { return w.profiles }

// OnChange sets the callback run after each catalog swap.
func (w *TemplateWatch) OnChange(changed func(context.Context)) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.changed = changed
}

func (w *TemplateWatch) observe(ctx context.Context, obj any) {
	cm, ok := obj.(*corev1.ConfigMap)
	if !ok {
		return
	}
	if loaded := w.profiles.catalog.Load(); loaded != nil && maps.Equal(loaded.source, cm.Data) {
		return
	}
	next, err := parseCatalogData(cm.Data)
	w.mu.Lock()
	w.lastErr = err
	changed := w.changed
	w.mu.Unlock()
	if err != nil {
		w.diagnostics.Log(
			ctx,
			port.LevelWarn,
			"execution template catalog rejected; keeping the last snapshot",
			"error",
			err,
		)
		return
	}
	w.profiles.catalog.Store(next)
	w.diagnostics.Log(ctx, port.LevelInfo, "execution template catalog loaded")
	if changed != nil {
		changed(ctx)
	}
}

func parseCatalogData(data map[string]string) (*templateCatalog, error) {
	raw, ok := data[templatesDataKey]
	if !ok {
		return nil, fmt.Errorf("execution templates ConfigMap has no %s", templatesDataKey)
	}
	c, err := parseTemplates([]byte(raw))
	if err != nil {
		return nil, err
	}
	if history, ok := data[historyDataKey]; ok {
		if c.history, err = parseHistory([]byte(history)); err != nil {
			return nil, err
		}
	}
	c.source = maps.Clone(data)
	return c, nil
}
