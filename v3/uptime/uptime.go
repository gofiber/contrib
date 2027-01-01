package uptime

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/fnv"
	"net"
	"net/http"
	"os"
	"reflect"
	"strings"
	"sync"
	"time"

	"github.com/gofiber/contrib/v3/uptime/internal/storage"
	"github.com/gofiber/fiber/v3"
	fiberlog "github.com/gofiber/fiber/v3/log"
	fiberredis "github.com/gofiber/storage/redis/v3"
	utilsstrings "github.com/gofiber/utils/v2/strings"
)

// IDGenerator generates instance IDs.
type IDGenerator interface {
	NextID() int64
}

// runtime records service heartbeats and serves uptime history.
type runtime struct {
	config Config
	store  storage.Store

	targets []recordTarget

	ctx    context.Context
	cancel context.CancelFunc
	done   chan struct{}

	httpClient *http.Client

	closeOnce sync.Once

	storeMu           sync.Mutex
	storeReady        bool
	storeInit         chan struct{} // closed when the Init in flight returns
	registeredTargets map[string]struct{}

	errMu     sync.RWMutex
	lastErr   error
	lastErrAt time.Time

	maintenanceMu      sync.Mutex
	lastMaintenance    time.Time
	lastMaintenanceDay string

	snapshotMu       sync.Mutex
	snapshotCache    Snapshot
	snapshotCachedAt time.Time
	snapshotTTL      time.Duration
	snapshotHasCache bool
	snapshotErr      error
	snapshotRefresh  context.Context // the refresh in flight; ends when requests stop waiting for it
	snapshotWaiting  int
	refreshes        sync.WaitGroup // lets close wait for the refresh in flight
}

type recordTarget struct {
	service  storage.Service
	instance storage.Instance
	interval time.Duration
	probe    *endpointProbe
}

type endpointProbe struct {
	id                  string
	method              string
	url                 string
	headers             map[string]string
	timeout             time.Duration
	expectedStatusCodes map[int]struct{}
}

const (
	headerCacheControl        = "Cache-Control"
	headerXContentTypeOptions = "X-Content-Type-Options"
	headerAllow               = "Allow"

	// The client converts the target of a redirect, which takes seconds for one of
	// several megabytes, whatever the timeout. No ordinary endpoint sends this much.
	probeMaxHeaderBytes = 256 << 10

	// The shutdown waits this long for a store call or a callback that ignores its
	// canceled context. A Redis client gives up after 5 seconds by default.
	shutdownWait = 10 * time.Second
)

// New creates a Fiber handler that records uptime and serves the dashboard/API.
func New(config ...Config) fiber.Handler {
	u, err := newRuntime(config...)
	if err != nil {
		panic(fmt.Errorf("fiber: uptime middleware error -> %w", err))
	}
	return u.handler()
}

func newRuntime(config ...Config) (*runtime, error) {
	cfg, err := configDefault(config...).normalized()
	if err != nil {
		return nil, err
	}
	store, err := configuredStore(cfg)
	if err != nil {
		return nil, err
	}
	return newWithStore(cfg, store, time.Now())
}

func configuredStore(cfg Config) (storage.Store, error) {
	switch {
	case cfg.Store != nil && cfg.Storage != nil:
		return nil, ErrConflictingStorage
	case cfg.Storage != nil:
		return storage.NewExternalStore(cfg.Storage), nil
	case cfg.Store != nil:
		redisConfig, err := newRedisStoreConfig(cfg)
		if err != nil {
			return nil, err
		}
		return storage.NewRedisStore(redisConfig), nil
	default:
		return nil, ErrMissingStore
	}
}

func newRedisStoreConfig(cfg Config) (storage.RedisConfig, error) {
	const day = 24 * time.Hour
	// Validate before adding the extra day or converting to time.Duration.
	if cfg.RetentionDays > int((1<<63-1)/day)-1 {
		return storage.RedisConfig{}, ErrRetentionDaysOverflow
	}
	return storage.RedisConfig{
		Storage:   cfg.Store,
		KeyPrefix: cfg.StorageKeyPrefix,
		// One day past retention, so cleanup always wins in a live process and
		// the TTL only matters once nothing is left to run it.
		StateTTL: time.Duration(cfg.RetentionDays+1) * day,
	}, nil
}

// RemoveService deletes all Redis-backed uptime state for serviceID,
// including its history. Services are never removed automatically while their retention
// window is refreshed, so call this after retiring or renaming a service or an
// endpoint ID. Otherwise the old ID keeps its dashboard row and reports down.
//
// This also removes data written through NewRedisStore. keyPrefix must match
// the StorageKeyPrefix used by the middleware or factory; empty uses the default.
func RemoveService(ctx context.Context, store *fiberredis.Storage, keyPrefix, serviceID string) error {
	if store == nil {
		return ErrMissingStore
	}
	redisStore := storage.NewRedisStore(storage.RedisConfig{Storage: store, KeyPrefix: keyPrefix})
	if err := redisStore.Init(ctx); err != nil {
		return err
	}
	return redisStore.RemoveService(ctx, serviceID)
}

func newWithStore(cfg Config, store storage.Store, now time.Time) (*runtime, error) {
	ctx := context.Background()
	instanceID := cfg.InstanceID
	if instanceID == 0 && cfg.IDGenerator != nil {
		instanceID = cfg.IDGenerator.NextID()
	}
	if instanceID == 0 {
		instanceID = instanceIDForNode(cfg.NodeID)
	}

	targets := buildRecordTargets(cfg, now, instanceID)

	runCtx, cancel := context.WithCancel(context.Background())
	u := &runtime{
		config:     cfg,
		store:      store,
		targets:    targets,
		ctx:        runCtx,
		cancel:     cancel,
		done:       make(chan struct{}),
		httpClient: newProbeHTTPClient(),

		registeredTargets: make(map[string]struct{}),
	}

	if err := u.start(ctx, now); err != nil {
		u.setLastError(err)
		fiberlog.Errorf("uptime: startup degraded: %v", err)
	}

	go u.loop()
	registerShutdownHook(cfg.App, u)
	return u, nil
}

func (u *runtime) start(ctx context.Context, now time.Time) error {
	for _, target := range u.targets {
		if err := u.ensureTargetRegistered(ctx, target); err != nil {
			return err
		}
	}
	if err := u.runMaintenance(ctx, now, true); err != nil {
		return err
	}
	for _, target := range u.targets {
		if target.probe != nil {
			continue
		}
		if err := u.writeTargetHeartbeat(ctx, target, now); err != nil {
			return fmt.Errorf("initial heartbeat: %w", err)
		}
	}
	return nil
}

func buildRecordTargets(cfg Config, now time.Time, firstInstanceID int64) []recordTarget {
	hostname, _ := os.Hostname()
	targets := make([]recordTarget, 0, len(cfg.Endpoints)+1)
	nextInstanceID := func(index int) int64 {
		if index == 0 && firstInstanceID != 0 {
			return firstInstanceID
		}
		if cfg.InstanceID != 0 {
			return cfg.InstanceID + int64(index)
		}
		if cfg.IDGenerator != nil {
			if id := cfg.IDGenerator.NextID(); id != 0 {
				return id
			}
		}
		return instanceIDForNode(cfg.NodeID + int64(index))
	}
	addTarget := func(index int, service storage.Service, probe *endpointProbe) {
		instance := storage.Instance{
			ID:         nextInstanceID(index),
			ServiceID:  service.ID,
			Hostname:   hostname,
			PID:        os.Getpid(),
			StartedAt:  now,
			LastSeenAt: service.LastSeenAt,
		}
		targets = append(targets, recordTarget{
			service:  service,
			instance: instance,
			interval: service.SampleInterval,
			probe:    probe,
		})
	}

	index := 0
	if cfg.ServiceID != "" {
		addTarget(index, storage.Service{
			ID:             cfg.ServiceID,
			Name:           cfg.ServiceName,
			Description:    cfg.ServiceDescription,
			CreatedAt:      now,
			LastSeenAt:     now,
			SampleInterval: cfg.SampleInterval,
		}, nil)
		index++
	}
	for _, endpoint := range cfg.Endpoints {
		addTarget(index, storage.Service{
			ID:             endpoint.ID,
			Name:           endpoint.Name,
			Description:    endpoint.Description,
			CreatedAt:      now,
			SampleInterval: endpoint.Interval,
		}, newEndpointProbe(endpoint))
		index++
	}
	return targets
}

func newEndpointProbe(endpoint EndpointConfig) *endpointProbe {
	expectedStatusCodes := make(map[int]struct{}, len(endpoint.ExpectedStatusCodes))
	for _, statusCode := range endpoint.ExpectedStatusCodes {
		expectedStatusCodes[statusCode] = struct{}{}
	}
	return &endpointProbe{
		id:                  endpoint.ID,
		method:              endpoint.Method,
		url:                 endpoint.URL,
		headers:             copyStringMap(endpoint.Headers),
		timeout:             endpoint.Timeout,
		expectedStatusCodes: expectedStatusCodes,
	}
}

func newProbeHTTPClient() *http.Client {
	return &http.Client{
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

// probeTransport returns a copy of base for a single probe. Its connections close
// when ctx ends, because a context alone does not interrupt a write to a target
// that has stopped reading, and the probe itself may wait for that write.
func probeTransport(ctx context.Context, base http.RoundTripper) http.RoundTripper {
	if base == nil {
		base = http.DefaultTransport
	}
	shared, ok := base.(*http.Transport)
	if !ok {
		return base // Its connections may serve other requests, too.
	}
	transport := shared.Clone()
	transport.DisableKeepAlives = true
	if limit := transport.MaxResponseHeaderBytes; limit <= 0 || limit > probeMaxHeaderBytes {
		transport.MaxResponseHeaderBytes = probeMaxHeaderBytes
	}
	if shared.TLSNextProto["h2"] != nil {
		// The copied entry may put connections into a pool that the application uses.
		// Without it, the dial function or another entry would turn HTTP/2 off.
		delete(transport.TLSNextProto, "h2")
		if transport.Protocols == nil {
			transport.Protocols = new(http.Protocols)
			transport.Protocols.SetHTTP1(true)
			transport.Protocols.SetHTTP2(true)
		}
	}
	legacyDial, legacyDialTLS := shared.Dial, shared.DialTLS //nolint:staticcheck // Deprecated, but still in effect.
	dial := shared.DialContext
	if dial == nil && legacyDial == nil {
		dial = new(net.Dialer).DialContext
	}
	transport.DialContext = probeDial(ctx, dial, legacyDial)
	transport.DialTLSContext = probeDial(ctx, shared.DialTLSContext, legacyDialTLS)
	return transport
}

type dialFunc = func(ctx context.Context, network, address string) (net.Conn, error)

// probeDial returns dial, or else the deprecated hook legacy, for connections that
// close when ctx ends. It returns nil if there is neither.
func probeDial(ctx context.Context, dial dialFunc, legacy func(network, address string) (net.Conn, error)) dialFunc {
	if dial == nil {
		if legacy == nil {
			return nil
		}
		dial = func(_ context.Context, network, address string) (net.Conn, error) { return legacy(network, address) }
	}
	return func(_ context.Context, network, address string) (net.Conn, error) {
		conn, err := dial(ctx, network, address)
		if err != nil || conn == nil {
			return conn, err
		}
		raw := conn
		if secured, ok := conn.(interface{ NetConn() net.Conn }); ok {
			raw = secured.NetConn() // Closing the TLS connection would wait for the write, too.
		}
		context.AfterFunc(ctx, func() { _ = raw.Close() })
		return conn, nil
	}
}

func registerShutdownHook(app *fiber.App, u *runtime) {
	if app == nil || u == nil {
		return
	}
	app.Hooks().OnPreShutdown(u.close)
}

func (u *runtime) close() error {
	if u == nil {
		return nil
	}
	var err error
	u.closeOnce.Do(func() {
		if u.cancel != nil {
			u.snapshotMu.Lock()
			u.cancel() // Under the lock, so that no refresh starts after it.
			u.snapshotMu.Unlock()
			stopped := make(chan struct{})
			go func() {
				defer close(stopped)
				u.refreshes.Wait()
				if u.done != nil {
					<-u.done
				}
			}()
			select {
			case <-stopped:
			case <-time.After(shutdownWait):
				err = errors.New("uptime: a store call, probe or callback goes on although its context is canceled")
				return
			}
		}
		if u.store != nil {
			err = u.store.Close()
		}
	})
	return err
}

func (u *runtime) lastError() (time.Time, error) {
	if u == nil {
		return time.Time{}, nil
	}
	u.errMu.RLock()
	defer u.errMu.RUnlock()
	return u.lastErrAt, u.lastErr
}

func (u *runtime) handler() fiber.Handler {
	return func(c fiber.Ctx) error {
		if u == nil {
			return fiber.NewError(fiber.StatusInternalServerError, "uptime unavailable")
		}
		if u.config.Next != nil && u.config.Next(c) {
			return c.Next()
		}

		page := dashboardPath(c, u.config.UI.Path)
		route := matchUptimeRoute(c.Path(), page)
		// No route guarding the page ran for a refused request, and the headers set for the page
		// would be sent with Fiber's answer to the refusal.
		if route == "" || refused(c) {
			return c.Next()
		}

		method := c.Method()
		if method != fiber.MethodGet && method != fiber.MethodHead {
			c.Set(headerAllow, "GET, HEAD")
			return fiber.ErrMethodNotAllowed
		}

		switch route {
		case routeDashboard:
			return u.serveDashboard(c, page+"/api/status")
		case routeStatus:
			return u.serveStatusJSON(c)
		default:
			return fiber.ErrNotFound
		}
	}
}

// replayPackage is the package of the key Fiber marks a refused request with. Being internal, it
// cannot be imported, so the key is recognised by the package its type belongs to.
var replayPackage = reflect.TypeFor[fiber.App]().PkgPath() + "/internal/errorreplay"

// refused reports whether the server refused this request while reading it. Fiber runs the Use
// chain for such a request all the same, with the routes skipped, discards the error and the body
// the chain produced, and sends its own answer with the headers the chain left.
func refused(c fiber.Ctx) (marked bool) {
	c.RequestCtx().VisitUserValuesAll(func(key, _ any) {
		marked = marked || (key != nil && reflect.TypeOf(key).PkgPath() == replayPackage)
	})
	return marked
}

const (
	routeDashboard = "dashboard"
	routeStatus    = "status"
)

func matchUptimeRoute(path, page string) string {
	switch path {
	case page, page + "/":
		return routeDashboard
	case page + "/api/status":
		return routeStatus
	default:
		return ""
	}
}

// dashboardPath returns the path of the dashboard under the mount point that the
// request came through. There is only one, so that the middleware an application
// registers for that path always runs in front of the page.
func dashboardPath(c fiber.Ctx, uiPath string) string {
	uiPath = strings.TrimSuffix(uiPath, "/") // only the root has one
	if !c.IsMiddleware() {
		return uiPath
	}
	// The router ignores a slash at the end of a pattern, and that of a mounted
	// sub-app always has one.
	mount := strings.TrimSuffix(strings.TrimRight(c.FullPath(), "/"), "/*")
	if mount == "" {
		return uiPath
	}
	prefix, page := mount, uiPath
	if !c.App().Config().CaseSensitive { // The router compares like this.
		prefix, page = utilsstrings.ToLower(mount), utilsstrings.ToLower(uiPath)
	}
	switch {
	case strings.ContainsAny(mount, `:*+\`), // not a literal path
		strings.HasPrefix(page+"/", prefix+"/"),
		page != "" && prefix == page+"/api/status": // for the JSON alone
		return uiPath
	}
	return mount + uiPath
}

func (u *runtime) serveStatusJSON(c fiber.Ctx) error {
	c.Set(headerCacheControl, "no-store")
	c.Set(headerXContentTypeOptions, "nosniff")
	c.Set(fiber.HeaderContentType, fiber.MIMEApplicationJSONCharsetUTF8)

	status, err := u.cachedSnapshot(c.Context())
	if err != nil {
		fiberlog.Errorf("uptime: status unavailable: %v", err)
		return fiber.NewError(fiber.StatusInternalServerError, "uptime status unavailable")
	}
	return c.Status(fiber.StatusOK).JSON(&status)
}

func (u *runtime) serveDashboard(c fiber.Ctx, apiPath string) error {
	c.Set(headerCacheControl, "no-store")
	c.Set(headerXContentTypeOptions, "nosniff")
	c.Set(fiber.HeaderContentType, fiber.MIMETextHTMLCharsetUTF8)

	status, err := u.cachedSnapshot(c.Context())
	if err != nil {
		fiberlog.Errorf("uptime: dashboard unavailable: %v", err)
		return fiber.NewError(fiber.StatusInternalServerError, "uptime dashboard unavailable")
	}
	html, err := renderDashboardHTML(u.config, status, apiPath)
	if err != nil {
		fiberlog.Errorf("uptime: dashboard render failed: %v", err)
		return fiber.NewError(fiber.StatusInternalServerError, "uptime dashboard render failed")
	}
	return c.Status(fiber.StatusOK).SendString(html)
}

func (u *runtime) loop() {
	defer close(u.done)

	var wg sync.WaitGroup
	for _, target := range u.targets {
		wg.Go(func() {
			u.recordLoop(target)
		})
	}

	<-u.ctx.Done()
	wg.Wait()
}

func (u *runtime) recordLoop(target recordTarget) {
	if target.probe != nil {
		_ = u.recordTarget(u.ctx, target, time.Now())
	}

	ticker := time.NewTicker(target.interval)
	defer ticker.Stop()

	for {
		select {
		case <-u.ctx.Done():
			return
		case now := <-ticker.C:
			_ = u.recordTarget(u.ctx, target, now)
		}
	}
}

func (u *runtime) recordTarget(ctx context.Context, target recordTarget, now time.Time) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	default:
	}

	if err := u.ensureTargetRegistered(ctx, target); err != nil {
		u.setLastError(err)
		fiberlog.Errorf("uptime: register target: %v", err)
		return err
	}
	if target.probe != nil && !u.probeEndpoint(ctx, target.probe) {
		// A failed probe intentionally does not write a heartbeat, but the
		// configured service is still active and must retain its metadata.
		if err := u.store.UpsertService(ctx, target.service); err != nil {
			err = fmt.Errorf("refresh service registration: %w", err)
			u.setLastError(err)
			fiberlog.Errorf("uptime: %v", err)
			return err
		}
		if err := u.runMaintenance(ctx, now, false); err != nil {
			return err
		}
		return nil
	}
	if err := u.writeTargetHeartbeat(ctx, target, now); err != nil {
		return err
	}
	return u.runMaintenance(ctx, now, false)
}

func (u *runtime) ensureTargetRegistered(ctx context.Context, target recordTarget) error {
	if err := u.ensureStoreReady(ctx); err != nil {
		return err
	}

	u.storeMu.Lock()
	if u.registeredTargets == nil {
		u.registeredTargets = make(map[string]struct{})
	}
	_, registered := u.registeredTargets[target.service.ID]
	u.storeMu.Unlock()
	if registered {
		return nil
	}

	if err := u.store.UpsertService(ctx, target.service); err != nil {
		return fmt.Errorf("upsert service: %w", err)
	}
	if err := u.store.UpsertInstance(ctx, target.instance); err != nil {
		return fmt.Errorf("upsert instance: %w", err)
	}

	u.storeMu.Lock()
	u.registeredTargets[target.service.ID] = struct{}{}
	u.storeMu.Unlock()
	return nil
}

// ensureStoreReady runs one Init at a time without holding storeMu across it, so a
// caller waits for another's attempt only as long as its own context allows.
func (u *runtime) ensureStoreReady(ctx context.Context) error {
	u.storeMu.Lock()
	for u.storeInit != nil {
		inFlight := u.storeInit
		u.storeMu.Unlock()
		select {
		case <-inFlight:
		case <-ctx.Done():
			return fmt.Errorf("init store: %w", ctx.Err())
		}
		u.storeMu.Lock()
	}
	if u.storeReady {
		u.storeMu.Unlock()
		return nil
	}
	done := make(chan struct{})
	u.storeInit = done
	u.storeMu.Unlock()

	ready := false
	defer func() {
		u.storeMu.Lock()
		u.storeReady = ready
		u.storeInit = nil
		u.storeMu.Unlock()
		close(done)
	}()
	if err := u.store.Init(ctx); err != nil {
		return fmt.Errorf("init store: %w", err)
	}
	ready = true
	return nil
}

func (u *runtime) writeTargetHeartbeat(ctx context.Context, target recordTarget, now time.Time) error {
	heartbeat := storage.Heartbeat{
		ServiceID:  target.service.ID,
		InstanceID: target.instance.ID,
		Day:        dayOf(now, u.config.Timezone),
		Slot:       slotOf(now, target.interval, u.config.Timezone),
		SeenAt:     now,
	}
	if err := u.store.WriteHeartbeat(ctx, heartbeat); err != nil {
		u.setLastError(err)
		fiberlog.Errorf("uptime: write heartbeat: %v", err)
		return err
	}
	u.clearLastError()
	return nil
}

func (u *runtime) probeEndpoint(ctx context.Context, probe *endpointProbe) (success bool) {
	var statusCode int
	if hook := u.config.OnProbeResult; hook != nil {
		started := time.Now()
		defer func() {
			// Skip only probes that shutdown interrupted before a response arrived.
			if ctx.Err() != nil && statusCode == 0 {
				return
			}
			checkedAt := time.Now()
			reportProbeResult(ctx, hook, ProbeResult{
				EndpointID: probe.id,
				CheckedAt:  checkedAt,
				Duration:   checkedAt.Sub(started),
				Success:    success,
				StatusCode: statusCode,
			})
		}()
	}

	probeCtx, cancel := context.WithTimeout(ctx, probe.timeout)
	defer cancel()

	req, err := http.NewRequestWithContext(probeCtx, probe.method, probe.url, nil)
	if err != nil {
		return false
	}
	for key, value := range probe.headers {
		req.Header.Set(key, value)
	}

	client := *newProbeHTTPClient()
	if u.httpClient != nil {
		client = *u.httpClient
	}
	client.Transport = probeTransport(probeCtx, client.Transport)
	resp, err := client.Do(req)
	if err != nil {
		return false
	}
	statusCode = resp.StatusCode
	_ = resp.Body.Close()
	return probe.statusAllowed(statusCode)
}

func reportProbeResult(ctx context.Context, hook func(context.Context, ProbeResult), result ProbeResult) {
	returned := false
	defer func() {
		// Panic values may hold request secrets, so only the endpoint is logged.
		// A runtime.Goexit lands here too and is logged the same way.
		_ = recover()
		if !returned {
			fiberlog.Errorf("uptime: probe result hook did not return normally: endpoint=%q", result.EndpointID)
		}
	}()
	hook(ctx, result)
	returned = true
}

func (p *endpointProbe) statusAllowed(statusCode int) bool {
	if len(p.expectedStatusCodes) == 0 {
		return statusCode >= 200 && statusCode < 400
	}
	_, ok := p.expectedStatusCodes[statusCode]
	return ok
}

func (u *runtime) runMaintenance(ctx context.Context, now time.Time, force bool) error {
	today := dayOf(now, u.config.Timezone)

	u.maintenanceMu.Lock()
	defer u.maintenanceMu.Unlock()

	if !force && u.lastMaintenanceDay == today && now.Sub(u.lastMaintenance) < maintenanceInterval {
		return nil
	}
	if err := u.ensureStoreReady(ctx); err != nil {
		u.setLastError(err)
		fiberlog.Errorf("uptime: init store for maintenance: %v", err)
		return err
	}

	expectedSlots := func(service storage.Service, day string) int {
		interval := u.serviceSampleInterval(service)
		return expectedSlotsForServiceDay(day, service.CreatedAt, interval, u.config.Timezone)
	}
	if err := u.store.RollupDaily(ctx, storage.RollupOptions{
		BeforeDay:     today,
		ExpectedSlots: expectedSlots,
	}); err != nil {
		u.setLastError(err)
		fiberlog.Errorf("uptime: rollup daily: %v", err)
		return err
	}

	dailyBefore := addDays(today, -u.config.RetentionDays, u.config.Timezone)
	samplesBefore := addDays(today, -1, u.config.Timezone)
	if err := u.store.Cleanup(ctx, storage.CleanupOptions{
		DailyBeforeDay:   dailyBefore,
		SamplesBeforeDay: samplesBefore,
	}); err != nil {
		u.setLastError(err)
		fiberlog.Errorf("uptime: cleanup: %v", err)
		return err
	}

	u.lastMaintenance = now
	u.lastMaintenanceDay = today
	return nil
}

func (u *runtime) setLastError(err error) {
	if err == nil {
		return
	}
	u.errMu.Lock()
	u.lastErr = err
	u.lastErrAt = time.Now()
	u.errMu.Unlock()
}

func (u *runtime) clearLastError() {
	u.errMu.Lock()
	u.lastErr = nil
	u.lastErrAt = time.Time{}
	u.errMu.Unlock()
}

func instanceIDForNode(nodeID int64) int64 {
	host, _ := os.Hostname()
	h := fnv.New64a()
	_, _ = h.Write([]byte(host))
	var buf [32]byte
	binary.LittleEndian.PutUint64(buf[0:8], uint64(time.Now().UnixNano()))
	binary.LittleEndian.PutUint64(buf[8:16], uint64(os.Getpid()))
	binary.LittleEndian.PutUint64(buf[16:24], uint64(nodeID))
	if _, err := rand.Read(buf[24:32]); err != nil {
		binary.LittleEndian.PutUint64(buf[24:32], uint64(time.Now().UnixNano()<<7))
	}
	_, _ = h.Write(buf[:])
	return int64(h.Sum64() & 0x7fffffffffffffff)
}
