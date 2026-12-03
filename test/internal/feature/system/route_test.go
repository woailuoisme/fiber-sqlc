// 本文件验证两个探针的分工与边界：存活探针不碰依赖；就绪探针并发探测、关键依赖失败给 503、非关键依赖失败给 200 degraded；
// 探测失败的细节只进日志，绝不进响应体。
package system_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gofiber/fiber/v3"
	"github.com/google/go-cmp/cmp/cmpopts"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"cfiber/internal/feature/system"
	"cfiber/pkg/logger"
	"cfiber/test/testutil"
)

// errInternal 模拟底层驱动的真实报错：它带着目标地址与凭据，这类内容绝不能出现在响应体里。
var errInternal = errors.New(
	`dial tcp 10.0.0.5:5432: connect: connection refused (user=app password=hunter2)`)

var ignoreReadinessLatency = cmpopts.IgnoreFields(system.ComponentCheck{}, "Latency")

// stubPinger 是可控的探测替身。
type stubPinger struct {
	err error
	// seenDeadline / seenBudget 记录调用时 ctx 是否带截止时间与剩余预算，
	// 用于验证"探针必须带超时"这条策略确实落到了探测上。
	seenDeadline *bool
	seenBudget   *time.Duration
}

func (s stubPinger) Ping(ctx context.Context) error {
	if s.seenDeadline != nil {
		deadline, ok := ctx.Deadline()
		*s.seenDeadline = ok
		if ok {
			*s.seenBudget = time.Until(deadline)
		}
	}
	return s.err
}

// newProbe 按给定的探测结果装配探针路由，回传引擎与日志缓冲。
func newProbe(t *testing.T, database, cache system.Pinger) (*fiber.App, *bytes.Buffer) {
	t.Helper()

	logs := &bytes.Buffer{}
	l := logger.NewWithOptions(
		logger.WithLevel("debug"),
		logger.WithChannel("json"),
		logger.WithWriter(logs),
	)

	app := fiber.New()
	system.RegisterRoutes(app, system.NewSystemHandler(system.NewSystemService(system.SystemDeps{
		Database: database,
		Cache:    cache,
	}), l))
	return app, logs
}

// get 驱动一次请求，回传状态码与原始响应体。
func get(t *testing.T, app *fiber.App, path string) (int, string) {
	t.Helper()

	resp, err := app.Test(httptest.NewRequest(http.MethodGet, path, nil))
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()

	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	return resp.StatusCode, string(body)
}

// TestLivenessIgnoresDependencies 锁定存活探针的边界：依赖全挂也必须返回 200。
// 它一旦去查依赖，"数据库抖动 → 容器被反复重启" 就会真实发生。
func TestLivenessIgnoresDependencies(t *testing.T) {
	engine, logs := newProbe(t, stubPinger{err: errInternal}, stubPinger{err: errInternal})

	status, body := get(t, engine, "/livez")
	assert.Equal(t, http.StatusOK, status)
	assert.JSONEq(t, `{"status":"ok"}`, body)
	assert.Empty(t, logs.String(), "存活探针不该产生任何探测日志")

	// 校验已彻底移除的 /healthz 返回 404
	oldStatus, _ := get(t, engine, "/healthz")
	assert.Equal(t, http.StatusNotFound, oldStatus)
}

// TestRootEndpointReturnsOK 验证根路径 GET / 返回 200 与 JSON 存活状态。
func TestRootEndpointReturnsOK(t *testing.T) {
	engine, _ := newProbe(t, stubPinger{}, stubPinger{})

	status, body := get(t, engine, "/")
	assert.Equal(t, http.StatusOK, status)
	assert.JSONEq(t, `{"status":"ok"}`, body)
}

// TestReadinessAllHealthy 覆盖全通路径。
func TestReadinessAllHealthy(t *testing.T) {
	engine, _ := newProbe(t, stubPinger{}, stubPinger{})

	status, body := get(t, engine, "/readyz")
	require.Equal(t, http.StatusOK, status)

	var got system.ReadinessResponse
	require.NoError(t, json.Unmarshal([]byte(body), &got))
	testutil.AssertEqual(t, system.ReadinessResponse{
		Status: system.StatusReady,
		Checks: map[string]system.ComponentCheck{
			system.ComponentDatabase: {Status: system.CheckHealthy, Driver: "postgres", Critical: true},
			system.ComponentCache:    {Status: system.CheckHealthy, Driver: "valkey", Critical: false},
		},
	}, got, ignoreReadinessLatency)
}

// TestReadinessReportsUnreachableDependency 覆盖关键项失败 503 路径：状态码、状态词与逐组件明细。
func TestReadinessReportsUnreachableDependency(t *testing.T) {
	engine, _ := newProbe(t, stubPinger{err: errInternal}, stubPinger{})

	status, body := get(t, engine, "/readyz")
	require.Equal(t, http.StatusServiceUnavailable, status)

	var got system.ReadinessResponse
	require.NoError(t, json.Unmarshal([]byte(body), &got))
	testutil.AssertEqual(t, system.ReadinessResponse{
		Status: system.StatusNotReady,
		Checks: map[string]system.ComponentCheck{
			system.ComponentDatabase: {Status: system.CheckUnreachable, Driver: "postgres", Critical: true},
			system.ComponentCache:    {Status: system.CheckHealthy, Driver: "valkey", Critical: false},
		},
	}, got, ignoreReadinessLatency)
}

// TestReadinessDegradedWhenNonCriticalFails 验证非关键项（如缓存）失败时降级返回 200 与 degraded 状态。
func TestReadinessDegradedWhenNonCriticalFails(t *testing.T) {
	engine, logs := newProbe(t, stubPinger{}, stubPinger{err: errors.New("valkey cluster partition")})

	status, body := get(t, engine, "/readyz")
	require.Equal(t, http.StatusOK, status)

	var got system.ReadinessResponse
	require.NoError(t, json.Unmarshal([]byte(body), &got))
	testutil.AssertEqual(t, system.ReadinessResponse{
		Status: system.StatusDegraded,
		Checks: map[string]system.ComponentCheck{
			system.ComponentDatabase: {Status: system.CheckHealthy, Driver: "postgres", Critical: true},
			system.ComponentCache:    {Status: system.CheckDegraded, Driver: "valkey", Critical: false},
		},
	}, got, ignoreReadinessLatency)

	assert.Contains(t, logs.String(), "valkey cluster partition")
	assert.Contains(t, logs.String(), system.ComponentCache)
}

// TestReadinessKeepsErrorDetailOutOfResponse 是本组里最要紧的一条：底层错误常含目标地址与
// 凭据，它必须只出现在日志里。
func TestReadinessKeepsErrorDetailOutOfResponse(t *testing.T) {
	engine, logs := newProbe(t, stubPinger{err: errInternal}, stubPinger{})

	_, body := get(t, engine, "/readyz")

	for _, leak := range []string{"10.0.0.5", "hunter2", "connection refused"} {
		assert.NotContains(t, body, leak, "响应体不得带出底层错误细节")
	}

	assert.Contains(t, logs.String(), "10.0.0.5", "但细节必须留在日志里，否则无从排查")
	assert.Contains(t, logs.String(), system.ComponentDatabase, "日志要能指出是哪个组件")
}

// TestReadinessAppliesTimeout 锁定"探针必须带超时"：探测收到的 ctx 必须有截止时间，
// 且预算不超过 handler 声明的上限。挂住的连接不该把探针一起拖死。
func TestReadinessAppliesTimeout(t *testing.T) {
	var (
		hasDeadline bool
		budget      time.Duration
	)
	engine, _ := newProbe(t,
		stubPinger{seenDeadline: &hasDeadline, seenBudget: &budget},
		stubPinger{},
	)

	_, _ = get(t, engine, "/readyz")

	assert.True(t, hasDeadline, "探测必须拿到带截止时间的 ctx")
	assert.Positive(t, budget)
	assert.LessOrEqual(t, budget, 2*time.Second)
}

// TestReadinessUnconfiguredDependency 覆盖"依赖没接进来"：应当报未就绪，而不是 panic。
func TestReadinessUnconfiguredDependency(t *testing.T) {
	engine, _ := newProbe(t, nil, stubPinger{})

	status, body := get(t, engine, "/readyz")
	assert.Equal(t, http.StatusServiceUnavailable, status)
	assert.Contains(t, body, system.CheckUnreachable)
}

// stubComponent 模拟实现 Driver 和 Enabled 契约的基础设施组件。
type stubComponent struct {
	driver  string
	enabled bool
	err     error
}

func (s stubComponent) Ping(ctx context.Context) error {
	return s.err
}

func (s stubComponent) Driver() string {
	return s.driver
}

func (s stubComponent) Enabled() bool {
	return s.enabled
}

// TestReadinessWithExtendedComponents 验证 storage(garage), search(meilisearch), realtime(centrifugo), imgproxy 接入。
func TestReadinessWithExtendedComponents(t *testing.T) {
	logs := &bytes.Buffer{}
	l := logger.NewWithOptions(
		logger.WithLevel("debug"),
		logger.WithChannel("json"),
		logger.WithWriter(logs),
	)

	app := fiber.New()
	svc := system.NewSystemService(system.SystemDeps{
		Database: stubPinger{},
		Cache:    stubPinger{},
		Storage:  stubComponent{driver: "garage", enabled: true},
		Search:   stubComponent{driver: "meilisearch", enabled: true},
		Realtime: stubComponent{driver: "centrifugo", enabled: false},
		Imgproxy: stubComponent{driver: "imgproxy", enabled: false},
		Mailer:   stubComponent{driver: "mailpit", enabled: true},
	})
	system.RegisterRoutes(app, system.NewSystemHandler(svc, l))

	status, body := get(t, app, "/readyz")
	require.Equal(t, http.StatusOK, status)

	var got system.ReadinessResponse
	require.NoError(t, json.Unmarshal([]byte(body), &got))
	testutil.AssertEqual(t, system.ReadinessResponse{
		Status: system.StatusReady,
		Checks: map[string]system.ComponentCheck{
			system.ComponentDatabase: {Status: system.CheckHealthy, Driver: "postgres", Critical: true},
			system.ComponentCache:    {Status: system.CheckHealthy, Driver: "valkey"},
			system.ComponentStorage:  {Status: system.CheckHealthy, Driver: "garage"},
			system.ComponentSearch:   {Status: system.CheckHealthy, Driver: "meilisearch"},
			system.ComponentRealtime: {Status: system.CheckDisabled, Driver: "centrifugo"},
			system.ComponentImgproxy: {Status: system.CheckDisabled, Driver: "imgproxy"},
			system.ComponentMailer:   {Status: system.CheckHealthy, Driver: "mailpit"},
		},
	}, got, ignoreReadinessLatency)
}

// TestReadinessDegradedWhenExtendedComponentFails 验证启用的扩展组件故障时优雅降级为 degraded。
func TestReadinessDegradedWhenExtendedComponentFails(t *testing.T) {
	logs := &bytes.Buffer{}
	l := logger.NewWithOptions(
		logger.WithLevel("debug"),
		logger.WithChannel("json"),
		logger.WithWriter(logs),
	)

	app := fiber.New()
	svc := system.NewSystemService(system.SystemDeps{
		Database: stubPinger{},
		Cache:    stubPinger{},
		Storage:  stubComponent{driver: "garage", enabled: true},
		Imgproxy: stubComponent{driver: "imgproxy", enabled: true, err: errors.New("imgproxy connection refused")},
	})
	system.RegisterRoutes(app, system.NewSystemHandler(svc, l))

	status, body := get(t, app, "/readyz")
	require.Equal(t, http.StatusOK, status)

	var got system.ReadinessResponse
	require.NoError(t, json.Unmarshal([]byte(body), &got))
	testutil.AssertEqual(t, system.ReadinessResponse{
		Status: system.StatusDegraded,
		Checks: map[string]system.ComponentCheck{
			system.ComponentDatabase: {Status: system.CheckHealthy, Driver: "postgres", Critical: true},
			system.ComponentCache:    {Status: system.CheckHealthy, Driver: "valkey"},
			system.ComponentStorage:  {Status: system.CheckHealthy, Driver: "garage"},
			system.ComponentImgproxy: {Status: system.CheckDegraded, Driver: "imgproxy"},
		},
	}, got, ignoreReadinessLatency)
	assert.Contains(t, logs.String(), "imgproxy connection refused")
}
