// Package adminaccess 定义管理密钥的显式授权，不依赖 HTTP 或数据库实现。
package adminaccess

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"
)

type Rule struct {
	Permissions      []string `json:"permissions"`
	GroupIDs         []int64  `json:"group_ids"`
	AllGroups        bool     `json:"all_groups"`
	IncludeUngrouped bool     `json:"include_ungrouped"`
	AccountTypes     []string `json:"account_types"`
	Platforms        []string `json:"platforms"`
}

type Policy struct {
	RequireCompleteGroupRead bool     `json:"require_complete_group_read,omitempty"`
	FullAccess               bool     `json:"full_access,omitempty"`
	Rules                    []Rule   `json:"rules"`
	GlobalPermissions        []string `json:"global_permissions"`
}

type Principal struct {
	KeyUpdatedAt time.Time `json:"-"` // Authentication-time version, never a secret or a grant.
	KeyID        string
	KeyName      string
	CreatorID    int64
	Policy       Policy
}

type Account struct {
	ID       int64
	GroupIDs []int64
	Type     string
	Platform string
}

type principalContextKey struct{}

func WithPrincipal(ctx context.Context, principal *Principal) context.Context {
	return context.WithValue(ctx, principalContextKey{}, principal)
}

func FromContext(ctx context.Context) *Principal {
	principal, _ := ctx.Value(principalContextKey{}).(*Principal)
	return principal
}

// RestrictedFromContext 只返回需要资源限制和响应裁剪的密钥。
// 全权密钥仍保留原 Principal，供审计、限流和幂等隔离使用。
func RestrictedFromContext(ctx context.Context) *Principal {
	principal := FromContext(ctx)
	if principal != nil && !principal.Policy.FullAccess {
		return principal
	}
	return nil
}

// Matches 保持分组、类型和平台在同一规则中匹配，不拆开合并授权条件。
func (r Rule) Matches(a Account) bool {
	if !slices.Contains(r.AccountTypes, a.Type) || (len(r.Platforms) > 0 && !slices.Contains(r.Platforms, a.Platform)) {
		return false
	}
	if len(a.GroupIDs) == 0 {
		return r.IncludeUngrouped
	}
	if r.AllGroups {
		return true
	}
	for _, id := range a.GroupIDs {
		if id > 0 && slices.Contains(r.GroupIDs, id) {
			return true
		}
	}
	return false
}

func (p Policy) RulesFor(permission string) []Rule {
	rules := make([]Rule, 0)
	for _, r := range p.Rules {
		if slices.Contains(r.Permissions, permission) {
			rules = append(rules, r)
		}
	}
	return rules
}

// CompleteGroupReadIDs returns the single read boundary of a strict policy.
// The returned slice belongs to the policy. Never combine different read rules.
func (p Policy) CompleteGroupReadIDs() []int64 {
	if !p.RequireCompleteGroupRead || p.FullAccess {
		return nil
	}
	var read *Rule
	for i := range p.Rules {
		r := &p.Rules[i]
		if slices.Contains(r.Permissions, "accounts.read") {
			if read != nil || !r.explicitOpenAIOAuth() {
				return nil
			}
			read = r
		}
	}
	if read == nil {
		return nil
	}
	return read.GroupIDs
}

func (r Rule) explicitOpenAIOAuth() bool {
	return !r.AllGroups && !r.IncludeUngrouped && len(r.GroupIDs) > 0 &&
		len(r.Platforms) == 1 && r.Platforms[0] == "openai" &&
		len(r.AccountTypes) == 1 && r.AccountTypes[0] == "oauth"
}

func groupsWithin(groups, boundary []int64) bool {
	if len(groups) == 0 {
		return false
	}
	for _, id := range groups {
		if id <= 0 || !slices.Contains(boundary, id) {
			return false
		}
	}
	return true
}

// Complete membership is an additional condition. Action rules still need
// their own anchor and group changes still need their own target grant.
func (p Policy) allowsMembership(a Account) bool {
	return !p.RequireCompleteGroupRead || (a.Platform == "openai" && a.Type == "oauth" &&
		groupsWithin(a.GroupIDs, p.CompleteGroupReadIDs()))
}

func (p Policy) AllowsAccount(permission string, a Account) bool {
	if !p.allowsMembership(a) {
		return false
	}
	for _, r := range p.RulesFor(permission) {
		if r.Matches(a) {
			return true
		}
	}
	return false
}

// AllowsGroup 只有当前账户及目标分组在同一授权规则内，才能调整该关联。
func (p Policy) AllowsGroup(permission string, a Account, groupID int64) bool {
	if groupID <= 0 || !p.allowsMembership(a) ||
		(p.RequireCompleteGroupRead && !slices.Contains(p.CompleteGroupReadIDs(), groupID)) {
		return false
	}
	for _, r := range p.RulesFor(permission) {
		if r.Matches(a) && (r.AllGroups || slices.Contains(r.GroupIDs, groupID)) {
			return true
		}
	}
	return false
}

// AllowsGroupConfig 只授权显式勾选的分组配置动作；账户类型不适用于整个分组的配置。
// 分组与平台仍须命中同一规则，不能从不同规则拼接授权。
func (p Policy) AllowsGroupConfig(permission string, id int64, platform string) bool {
	if id <= 0 || (p.RequireCompleteGroupRead && (platform != "openai" || !slices.Contains(p.CompleteGroupReadIDs(), id))) {
		return false
	}
	for _, r := range p.RulesFor(permission) {
		if (r.AllGroups || slices.Contains(r.GroupIDs, id)) && (len(r.Platforms) == 0 || slices.Contains(r.Platforms, platform)) {
			return true
		}
	}
	return false
}

func ValidatePolicy(p Policy) error {
	if len(p.Rules) > 32 || len(p.GlobalPermissions) > 128 {
		return fmt.Errorf("授权规则数量超过限制")
	}
	var readGroups map[int64]struct{}
	if p.RequireCompleteGroupRead {
		boundary := p.CompleteGroupReadIDs()
		if p.FullAccess || len(p.GlobalPermissions) > 1 ||
			(len(p.GlobalPermissions) == 1 && p.GlobalPermissions[0] != "openai.oauth.authorize") {
			return fmt.Errorf("完整分组读取禁止全权及 OAuth 授权以外的全站权限")
		}
		if len(boundary) == 0 || len(boundary) > 1000 {
			return fmt.Errorf("完整分组读取需要唯一的 accounts.read 显式分组规则")
		}
		readGroups = make(map[int64]struct{}, len(boundary))
		for _, id := range boundary {
			readGroups[id] = struct{}{}
		}
	}
	catalog := make(map[string]string)
	for _, permission := range PermissionCatalog() {
		catalog[permission.ID] = permission.Scope
	}
	for _, permission := range p.GlobalPermissions {
		if catalog[permission] != "global" {
			return fmt.Errorf("无效的全站权限：%s", permission)
		}
	}
	for _, r := range p.Rules {
		if len(r.Permissions) > 64 || len(r.GroupIDs) > 1000 || len(r.AccountTypes) > 32 || len(r.Platforms) > 64 {
			return fmt.Errorf("授权范围超过限制")
		}
		if p.RequireCompleteGroupRead && !r.explicitOpenAIOAuth() {
			return fmt.Errorf("完整分组读取仅允许读取范围内的显式 OpenAI OAuth 分组")
		}
		for _, permission := range r.Permissions {
			if catalog[permission] != "account" && catalog[permission] != "group" {
				return fmt.Errorf("无效的资源权限：%s", permission)
			}
		}
		for _, id := range r.GroupIDs {
			if _, ok := readGroups[id]; p.RequireCompleteGroupRead && !ok {
				return fmt.Errorf("资源分组超出 accounts.read 范围")
			}
			if id <= 0 {
				return fmt.Errorf("分组 ID 必须是正整数")
			}
		}
		for _, kind := range r.AccountTypes {
			if !slices.Contains([]string{"oauth", "setup-token", "apikey", "upstream", "bedrock", "service_account"}, kind) {
				return fmt.Errorf("无效的账户类型：%s", kind)
			}
		}
		for _, platform := range r.Platforms {
			if strings.TrimSpace(platform) != platform || platform == "" || len(platform) > 64 || platform == "*" {
				return fmt.Errorf("无效的平台")
			}
		}
	}
	return nil
}
