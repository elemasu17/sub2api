package admin

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/adminaccess"
	infraerrors "github.com/Wei-Shaw/sub2api/internal/pkg/errors"
	"github.com/Wei-Shaw/sub2api/internal/pkg/openai"
	"github.com/Wei-Shaw/sub2api/internal/pkg/pagination"
	"github.com/Wei-Shaw/sub2api/internal/pkg/response"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
)

func scopedAdminAccountDTO(a *service.Account, p adminaccess.Policy, detail ...bool) gin.H {
	resource := adminaccess.Account{ID: a.ID, Type: a.Type, Platform: a.Platform, GroupIDs: a.GroupIDs}
	groups := []int64{}
	for _, g := range a.GroupIDs {
		if p.AllowsGroup("accounts.read", resource, g) {
			groups = append(groups, g)
		}
	}
	result := gin.H{"id": a.ID, "name": a.Name, "notes": a.Notes, "platform": a.Platform, "type": a.Type, "status": a.Status, "schedulable": a.Schedulable, "concurrency": a.Concurrency, "priority": a.Priority, "group_ids": groups, "expires_at": a.ExpiresAt, "rate_limit_reset_at": a.RateLimitResetAt, "overload_until": a.OverloadUntil, "temp_unschedulable_until": a.TempUnschedulableUntil}
	extra := gin.H{}
	// 兼容原账户读取结构，仅返回模型映射，凭证及扩展字段继续脱敏。
	if p.AllowsAccount("accounts.read", resource) {
		mapping := map[string]string{}
		switch raw := a.Credentials["model_mapping"].(type) {
		case map[string]string:
			for source, target := range raw {
				mapping[source] = target
			}
		case map[string]any:
			for source, target := range raw {
				if value, ok := target.(string); ok {
					mapping[source] = value
				}
			}
		}
		result["credentials"] = gin.H{"model_mapping": mapping}
		if len(detail) > 0 && detail[0] && a.IsOpenAI() {
			extra["openai_passthrough_effective"] = a.IsOpenAIPassthroughEnabled()
			result["extra"] = extra
		}
	}
	if p.AllowsAccount("accounts.identity.read", resource) {
		if len(detail) > 0 && detail[0] && p.AllowsAccount("openai.quota.read", resource) {
			if binding := scopedOAuthBinding(a); binding != nil {
				result["codex_oauth_binding"] = binding
				if condition := service.CodexDeletePrecondition(a, p); condition != nil {
					result["codex_delete_precondition"] = condition
				}
			}
		}
		credentials, _ := result["credentials"].(gin.H)
		if credentials == nil {
			credentials = gin.H{}
		}
		for _, key := range []string{"email", "plan_type", "subscription_expires_at"} {
			if value, ok := a.Credentials[key].(string); ok {
				credentials[key] = value
			}
		}
		result["credentials"] = credentials
		// 保留两处邮箱供调用方检查一致性，禁止回传其他扩展字段。
		if value, ok := a.Extra["email"].(string); ok {
			extra["email"] = value
		}
		result["extra"] = extra
		result["created_at"] = a.CreatedAt
	}
	if p.AllowsAccount("accounts.usage.read", resource) {
		for _, key := range []string{"codex_usage_updated_at", "codex_7d_used_percent", "codex_7d_reset_at"} {
			if value, ok := a.Extra[key]; ok {
				extra[key] = value
			}
		}
		result["extra"] = extra
	}
	return result
}

// ScopedAdminKeyAccounts 在原处理器前完成独立授权和安全输出。
func (h *AccountHandler) ScopedAdminKeyAccounts(c *gin.Context) {
	principal := adminaccess.RestrictedFromContext(c.Request.Context())
	if principal == nil {
		return
	}
	path := c.FullPath()
	if !strings.HasPrefix(path, "/api/v1/admin/accounts") {
		return
	}
	base := "/api/v1/admin/accounts"
	if path == base+"/:id/delete-codex-if-closed" && c.Request.Method == http.MethodPost {
		return // Dedicated handler and transaction both require a restricted principal.
	}
	if path == base+"/:id/recover-codex-auth-error" && c.Request.Method == http.MethodPost {
		return // Dedicated handler and transaction enforce restricted access.
	}
	if path == base+"/:id/pool-policy" {
		// The handler requires a restricted principal and checks both scopes.
		return
	}
	// The observation handler performs its own pre/post account authorization.
	if (path == base+"/:id/codex-usage-observation" || path == base+"/:id/codex-forwarded-weekly") && c.Request.Method == "GET" {
		if !adminaccess.RouteAllowed(principal.Policy, c.Request.Method, path) {
			c.Abort()
			response.Error(c, 403, "上游额度读取未授权")
		}
		return
	}
	c.Abort()
	if path == base+"/import/codex-session/capabilities" && c.Request.Method == "GET" {
		h.CodexSessionImportCapabilities(c)
		return
	}
	if path == base+"/import/codex-session/paused" && c.Request.Method == "POST" {
		h.ImportCodexSessionPaused(c)
		return
	}
	if path == base+"/import/codex-session/unscheduled" && c.Request.Method == "POST" {
		h.ImportCodexSessionUnscheduled(c)
		return
	}
	if path == base+"/:id/test" && c.Request.Method == "POST" {
		h.Test(c)
		return
	}
	// 静态默认映射不读取任何账户；权限独立于账户查看及凭证写入。
	if path == base+"/antigravity/default-model-mapping" && c.Request.Method == "GET" {
		if !adminaccess.RouteAllowed(principal.Policy, c.Request.Method, path) {
			response.Error(c, 403, "默认模型读取未授权")
			return
		}
		h.GetAntigravityDefaultModelMapping(c)
		return
	}
	if path == base+"/import/codex-session" && c.Request.Method == "POST" {
		h.scopedAdminImportCodexSession(c)
		return
	}
	if h.scopedAdminStatistics(c) {
		return
	}
	api, ok := h.adminService.(service.ScopedAdminAccounts)
	if !ok {
		response.Error(c, 503, "受限账户服务不可用")
		return
	}
	ctx := c.Request.Context()
	if path == base && c.Request.Method == "GET" {
		page, _ := strconv.Atoi(c.DefaultQuery("page", "1"))
		size, _ := strconv.Atoi(c.DefaultQuery("page_size", "20"))
		if page < 1 {
			page = 1
		}
		if size < 1 || size > 100 {
			size = 20
		}
		groupID := int64(0)
		// 空分组筛选与省略参数均表示不按分组筛选。
		if raw := c.Query("group"); raw != "" {
			var err error
			groupID, err = strconv.ParseInt(raw, 10, 64)
			if err != nil || groupID < -1 {
				response.BadRequest(c, "分组筛选无效")
				return
			}
		}
		accounts, total, err := api.ScopedAdminList(ctx, pagination.PaginationParams{Page: page, PageSize: size}, c.Query("platform"), c.Query("type"), c.Query("status"), c.Query("search"), groupID)
		if err != nil {
			response.Error(c, 503, "账户查询失败")
			return
		}
		items := make([]gin.H, 0, len(accounts))
		for i := range accounts {
			if principal.Policy.AllowsAccount("accounts.read", adminaccess.Account{ID: accounts[i].ID, GroupIDs: accounts[i].GroupIDs, Type: accounts[i].Type, Platform: accounts[i].Platform}) {
				items = append(items, scopedAdminAccountDTO(&accounts[i], principal.Policy))
			}
		}
		response.Paginated(c, items, total, page, size)
		return
	}
	id, _ := strconv.ParseInt(c.Param("id"), 10, 64)
	if path == base+"/:id/models/sync-upstream" && c.Request.Method == "POST" {
		if !adminaccess.RouteAllowed(principal.Policy, c.Request.Method, path) {
			response.Error(c, 403, "此路由未授权")
			return
		}
		a, err := h.adminService.GetAccount(ctx, id)
		resource := adminaccess.Account{ID: id, GroupIDs: accountGroupIDs(a), Type: accountType(a), Platform: accountPlatform(a)}
		if err != nil || a == nil || !principal.Policy.AllowsAccount("accounts.models.write", resource) {
			response.Error(c, 404, "账户不存在")
			return
		}
		// The normal handler owns upstream error mapping and model catalog
		// persistence. The scoped gate above only adds route and account scope.
		h.SyncUpstreamModels(c)
		return
	}

	if (path == base+"/:id" || path == base+"/:id/models") && c.Request.Method == "GET" {
		a, err := h.adminService.GetAccount(ctx, id)
		if err != nil || a == nil || !principal.Policy.AllowsAccount("accounts.read", adminaccess.Account{ID: id, GroupIDs: accountGroupIDs(a), Type: accountType(a), Platform: accountPlatform(a)}) {
			response.Error(c, 404, "账户不存在")
			return
		}
		if path == base+"/:id/models" {
			h.respondAvailableModels(c, a)
			return
		}
		dto := scopedAdminAccountDTO(a, principal.Policy, true)
		if dto["codex_delete_precondition"] != nil {
			c.Header("Cache-Control", "private, no-store")
		}
		if api, ok := h.adminService.(interface {
			CodexAuthRecoveryProof(context.Context, *service.Account) *service.CodexAuthProof
		}); ok && dto["codex_oauth_binding"] != nil && a.Status == service.StatusError && !a.Schedulable {
			c.Header("Cache-Control", "private, no-store")
			if proof := api.CodexAuthRecoveryProof(ctx, a); proof != nil {
				dto["codex_auth_error_recovery"] = proof
			}
		}
		response.Success(c, dto)
		return
	}
	if path == base+"/bulk-update" && c.Request.Method == "POST" {
		h.scopedAdminBulkUpdate(c, api)
		return
	}

	fields := map[string]json.RawMessage{}
	action := ""
	var run func(context.Context, *service.Account) (*service.Account, error)
	switch {
	case path == base && c.Request.Method == "POST":
		id = 0
		if c.ShouldBindJSON(&fields) != nil || fields == nil {
			response.Error(c, 400, "请求格式无效")
			return
		}
	case path == base+"/:id" && c.Request.Method == "PUT":
		if c.ShouldBindJSON(&fields) != nil || len(fields) == 0 {
			response.Error(c, 400, "请求格式无效")
			return
		}
	case path == base+"/:id" && c.Request.Method == "DELETE":
		action = "accounts.delete"
	case path == base+"/:id/schedulable" && c.Request.Method == "POST":
		if c.ShouldBindJSON(&fields) != nil || len(fields) != 1 || fields["schedulable"] == nil {
			response.Error(c, 400, "仅支持 schedulable 字段")
			return
		}
	case path == base+"/:id/clear-error" && c.Request.Method == "POST":
		action = "accounts.recover"
	case path == base+"/:id/refresh" && c.Request.Method == "POST":
		action = "accounts.refresh"
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, 60*time.Second)
		defer cancel()
		a, err := h.adminService.GetAccount(ctx, id)
		if err != nil || a == nil || !principal.Policy.AllowsAccount(action, adminaccess.Account{ID: id, GroupIDs: accountGroupIDs(a), Type: accountType(a), Platform: accountPlatform(a)}) {
			response.Error(c, 404, "账户不存在")
			return
		}

		run = func(txctx context.Context, a *service.Account) (*service.Account, error) {
			updated, _, err := h.refreshSingleAccount(txctx, a)
			if err != nil {
				code := infraerrors.Code(err)
				if a.IsOpenAIOAuth() && code == http.StatusBadGateway && infraerrors.Reason(err) == openai.RefreshGrantInvalidReason {
					return nil, err
				}
				if code != 400 && code != 403 && code != 404 && code != 409 && code != 503 {
					return nil, infraerrors.New(502, "SCOPED_REFRESH_FAILED", "上游刷新失败")
				}
			}
			return updated, err
		}
	default:
		response.Error(c, 403, "此账户操作未开放给受限管理密钥")
		return
	}
	if id <= 0 && path != base {
		response.Error(c, 400, "账户 ID 无效")
		return
	}
	a, err := api.ScopedAdminWrite(ctx, id, action, fields, run)
	if err != nil {
		if action == "accounts.refresh" && infraerrors.Code(err) == http.StatusBadGateway && infraerrors.Reason(err) == openai.RefreshGrantInvalidReason {
			response.ErrorWithDetails(c, http.StatusBadGateway, "上游刷新失败", openai.RefreshGrantInvalidReason, nil)
			return
		}
		scopedAdminAccountError(c, err)
		return
	}
	if id > 0 && fields["credentials"] != nil {
		h.invalidateScopedAccountToken(ctx, a)
	}
	response.Success(c, gin.H{"id": a.ID, "status": a.Status})
}
func accountGroupIDs(a *service.Account) []int64 {
	if a == nil {
		return nil
	}
	return a.GroupIDs
}
func accountType(a *service.Account) string {
	if a == nil {
		return ""
	}
	return a.Type
}
func accountPlatform(a *service.Account) string {
	if a == nil {
		return ""
	}
	return a.Platform
}

func scopedAdminAccountError(c *gin.Context, err error) {
	code, message := scopedAdminAccountErrorDetails(err)
	response.Error(c, code, message)
}

func scopedAdminAccountErrorDetails(err error) (int, string) {
	code := infraerrors.Code(err)
	message := "账户服务暂不可用"
	switch code {
	case 400:
		message = "请求参数无效"
	case 403:
		message = "操作未授权"
	case 404:
		message = "账户不存在"
	case 409:
		message = "账户正在处理，请稍后重试"
	case 502:
		message = "上游刷新失败"
	default:
		code = 503
	}
	return code, message
}

// scopedAdminBulkUpdate 沿用旧批量接口与结果结构，每个账户仍走锁内逐字段验权。
func (h *AccountHandler) scopedAdminBulkUpdate(c *gin.Context, api service.ScopedAdminAccounts) {
	var fields map[string]json.RawMessage
	if c.ShouldBindJSON(&fields) != nil || fields == nil {
		response.Error(c, 400, "请求格式无效")
		return
	}
	var ids []int64
	if json.Unmarshal(fields["account_ids"], &ids) != nil || len(ids) == 0 || len(ids) > 100 {
		response.Error(c, 400, "请明确指定 1 至 100 个账户 ID")
		return
	}
	delete(fields, "account_ids")
	// 不把全站筛选条件传给原批量服务，以免绕开账户范围。
	if _, exists := fields["filters"]; exists || len(fields) == 0 {
		response.Error(c, 400, "受限批量更新须明确指定账户及修改字段")
		return
	}
	uniqueIDs := make([]int64, 0, len(ids))
	for _, id := range ids {
		if id <= 0 {
			response.Error(c, 400, "账户 ID 无效")
			return
		}
		if !slices.Contains(uniqueIDs, id) {
			uniqueIDs = append(uniqueIDs, id)
		}
	}
	result := service.BulkUpdateAccountsResult{SuccessIDs: []int64{}, FailedIDs: []int64{}, Results: []service.BulkUpdateAccountResult{}}
	for _, id := range uniqueIDs {
		account, err := api.ScopedAdminWrite(c.Request.Context(), id, "", fields, nil)
		item := service.BulkUpdateAccountResult{AccountID: id, Success: err == nil}
		if err != nil {
			_, item.Error = scopedAdminAccountErrorDetails(err)
			result.Failed++
			result.FailedIDs = append(result.FailedIDs, id)
		} else {
			if fields["credentials"] != nil {
				h.invalidateScopedAccountToken(c.Request.Context(), account)
			}
			result.Success++
			result.SuccessIDs = append(result.SuccessIDs, id)
		}
		result.Results = append(result.Results, item)
	}
	response.Success(c, result)
}

// 凭证写入必须在数据库提交成功后清理令牌缓存，回滚不能发布旧状态。
func (h *AccountHandler) invalidateScopedAccountToken(ctx context.Context, account *service.Account) {
	if h.tokenCacheInvalidator == nil || account == nil {
		return
	}
	service.AfterAccountCommit(ctx, func(committed context.Context) {
		_ = h.tokenCacheInvalidator.InvalidateToken(committed, account)
	})
}
