package routes

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/sysutil"
	"github.com/Wei-Shaw/sub2api/internal/server/drain"
	"github.com/gin-gonic/gin"
	"github.com/redis/go-redis/v9"
)

// RegisterCommonRoutes 注册通用路由（健康检查、状态等）
func RegisterCommonRoutes(r *gin.Engine, db *sql.DB, redisClient *redis.Client) {
	// 健康检查（同时支持 GET 与 HEAD，兼容负载均衡器与 curl -I 探针）
	healthHandler := func(c *gin.Context) {
		c.Header(sysutil.BootIDHeader, sysutil.BootID())
		if drain.Draining() {
			c.JSON(http.StatusServiceUnavailable, gin.H{"status": "draining"})
			return
		}
		c.JSON(http.StatusOK, gin.H{"status": "ok"})
	}
	r.GET("/health", healthHandler)
	r.HEAD("/health", healthHandler)

	// 就绪检查只允许可写 PostgreSQL 主库和 Redis 主节点接收流量。
	// 失败时不把内部连接错误返回给探针或用户。
	r.GET("/ready", func(c *gin.Context) {
		ctx, cancel := context.WithTimeout(c.Request.Context(), 2*time.Second)
		defer cancel()
		if drain.Draining() {
			c.JSON(http.StatusServiceUnavailable, gin.H{"status": "draining"})
			return
		}
		if err := checkDataPlaneReady(ctx, db, redisClient); err != nil {
			c.JSON(http.StatusServiceUnavailable, gin.H{"status": "not_ready"})
			return
		}
		c.JSON(http.StatusOK, gin.H{"status": "ready"})
	})

	// Claude Code 遥测日志（忽略，直接返回200）
	r.POST("/api/event_logging/batch", func(c *gin.Context) {
		c.Status(http.StatusOK)
	})

	// Setup status endpoint (always returns needs_setup: false in normal mode)
	// This is used by the frontend to detect when the service has restarted after setup
	r.GET("/setup/status", func(c *gin.Context) {
		c.JSON(http.StatusOK, gin.H{
			"code": 0,
			"data": gin.H{
				"needs_setup": false,
				"step":        "completed",
			},
		})
	})
}

func checkDataPlaneReady(ctx context.Context, db *sql.DB, redisClient *redis.Client) error {
	if db == nil || redisClient == nil {
		return errors.New("data plane clients are unavailable")
	}

	var inRecovery bool
	if err := db.QueryRowContext(ctx, "SELECT pg_is_in_recovery()").Scan(&inRecovery); err != nil {
		return err
	}
	if inRecovery {
		return errors.New("postgresql is in recovery")
	}
	if err := redisClient.Ping(ctx).Err(); err != nil {
		return err
	}

	role, err := redisClient.Do(ctx, "ROLE").Result()
	if err != nil {
		return err
	}
	values, ok := role.([]interface{})
	if !ok || len(values) == 0 {
		return errors.New("redis role response is invalid")
	}
	roleName, ok := values[0].(string)
	if !ok || strings.ToLower(roleName) != "master" {
		return errors.New("redis is not the master")
	}
	return nil
}
