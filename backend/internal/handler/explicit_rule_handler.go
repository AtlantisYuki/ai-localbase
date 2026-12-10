package handler

import (
	"net/http"

	"ai-localbase/internal/model"
	"github.com/gin-gonic/gin"
)

// ListExplicitRules 列出知识库的 L1 顶层硬口径。
// @Summary 列出顶层现行硬口径
// @Tags ExplicitRules
// @Param id path string true "知识库 ID"
// @Param status query string false "active/archived/all，默认 active"
// @Param module query string false "业务模块筛选"
// @Param query query string false "关键词筛选"
// @Success 200 {object} map[string]interface{}
// @Failure 400,404 {object} map[string]interface{}
// @Router /api/knowledge-bases/{id}/explicit-rules [get]
func (h *AppHandler) ListExplicitRules(c *gin.Context) {
	items, err := h.appService.ListExplicitRules(
		c.Param("id"),
		c.Query("status"),
		c.Query("module"),
		c.Query("query"),
	)
	if err != nil {
		wikiHTTPError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{
		"knowledgeBaseId": c.Param("id"),
		"items":           items,
		"total":           len(items),
	})
}

// UpsertExplicitRule 显式创建或修订单条 L1 顶层硬口径。
// @Summary 创建或更新顶层现行硬口径
// @Tags ExplicitRules
// @Param id path string true "知识库 ID"
// @Param body body model.ExplicitRuleUpsertRequest true "规则内容"
// @Success 200,201 {object} map[string]interface{}
// @Failure 400,404,409 {object} map[string]interface{}
// @Router /api/knowledge-bases/{id}/explicit-rules [post]
func (h *AppHandler) UpsertExplicitRule(c *gin.Context) {
	var req model.ExplicitRuleUpsertRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "请求体必须为有效的规则 JSON 对象", "code": "invalid_input"})
		return
	}
	if ruleID := c.Param("ruleId"); ruleID != "" {
		req.ID = ruleID
	}
	rule, created, err := h.appService.UpsertExplicitRule(c.Param("id"), req)
	if err != nil {
		wikiHTTPError(c, err)
		return
	}
	status := http.StatusOK
	if created {
		status = http.StatusCreated
	}
	c.JSON(status, gin.H{
		"knowledgeBaseId": c.Param("id"),
		"rule":            rule,
		"created":         created,
	})
}

// ArchiveExplicitRule 显式归档或停用单条 L1 顶层硬口径。
// @Summary 归档顶层现行硬口径
// @Tags ExplicitRules
// @Param id path string true "知识库 ID"
// @Param ruleId path string true "规则 ID"
// @Param body body model.ExplicitRuleArchiveRequest true "停用原因"
// @Success 200 {object} map[string]interface{}
// @Failure 400,404 {object} map[string]interface{}
// @Router /api/knowledge-bases/{id}/explicit-rules/{ruleId}/archive [post]
func (h *AppHandler) ArchiveExplicitRule(c *gin.Context) {
	var req model.ExplicitRuleArchiveRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "请求体必须包含有效的 reason 字段", "code": "invalid_input"})
		return
	}
	rule, err := h.appService.ArchiveExplicitRule(c.Param("id"), c.Param("ruleId"), req.Reason)
	if err != nil {
		wikiHTTPError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{
		"knowledgeBaseId": c.Param("id"),
		"rule":            rule,
	})
}
