package service

import (
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"ai-localbase/internal/model"
)

func TestExplicitRuleLifecyclePersistenceAndGuards(t *testing.T) {
	dir := t.TempDir()
	stateFile := filepath.Join(dir, "state.json")
	store := NewAppStateStore(stateFile)
	s := NewAppService(nil, store, nil, model.ServerConfig{UploadDir: dir})
	t.Cleanup(func() { _ = s.Close() })

	kb1 := s.ListKnowledgeBases()[0]
	kb2, err := s.CreateKnowledgeBase(model.KnowledgeBaseInput{Name: "订单结算库", Description: "结算业务"})
	if err != nil {
		t.Fatalf("create kb2: %v", err)
	}
	doc1 := s.AddDocument(kb1.ID, model.Document{ID: "doc-101", KnowledgeBaseID: kb1.ID, Name: "20261106-api-脱敏-knowledge.md"})

	// 1. 新建 L1 顶层硬口径
	r1, created, err := s.UpsertExplicitRule(kb1.ID, model.ExplicitRuleUpsertRequest{
		Module:        "开放接口",
		Title:         "编号脱敏口径",
		Rule:          "开放平台查询接口统一返回账号编号后 4 位，禁止返回明文。",
		Priority:      10,
		EffectiveDate: "2026-11-06",
		SourceDocIDs:  []string{doc1.ID, doc1.ID},
		ConfirmedBy:   "user",
	})
	if err != nil || !created || r1.Status != ExplicitRuleStatusActive || len(r1.SourceDocIDs) != 1 {
		t.Fatalf("create rule1 failed: rule=%+v created=%v err=%v", r1, created, err)
	}

	// 2. 跨库或不存在文档 ID 应被拒绝
	if _, _, err := s.UpsertExplicitRule(kb1.ID, model.ExplicitRuleUpsertRequest{
		Title:        "错误来源",
		Rule:         "引用不存在的文档",
		SourceDocIDs: []string{"doc-missing"},
	}); err == nil {
		t.Fatal("expected unknown sourceDocId to fail")
	}

	// 3. 长度超限与非法日期应被拒绝
	if _, _, err := s.UpsertExplicitRule(kb1.ID, model.ExplicitRuleUpsertRequest{
		Title: "过长规则",
		Rule:  strings.Repeat("规", maxExplicitRuleBodyRunes+1),
	}); err == nil {
		t.Fatal("expected overly long rule to fail")
	}
	if _, _, err := s.UpsertExplicitRule(kb1.ID, model.ExplicitRuleUpsertRequest{
		Title:         "非法日期",
		Rule:          "正文有效",
		EffectiveDate: "20261106",
	}); err == nil {
		t.Fatal("expected non-ISO effectiveDate to fail")
	}

	// 4. 原子替换旧规则（supersedesId）
	r2, created, err := s.UpsertExplicitRule(kb1.ID, model.ExplicitRuleUpsertRequest{
		Module:        "开放接口",
		Title:         "编号脱敏口径（2026-12 修订）",
		Rule:          "开放平台查询接口默认脱敏显示后 4 位；授权内部服务凭签名头可按需申请全量。",
		Priority:      20,
		EffectiveDate: "2026-12-09",
		SourceDocIDs:  []string{doc1.ID},
		SupersedesID:  r1.ID,
	})
	if err != nil || !created || r2.SupersedesID != r1.ID {
		t.Fatalf("supersede rule failed: rule=%+v created=%v err=%v", r2, created, err)
	}

	activeList, err := s.ListExplicitRules(kb1.ID, "", "", "")
	if err != nil || len(activeList) != 1 || activeList[0].ID != r2.ID {
		t.Fatalf("expected only r2 active, got %+v err=%v", activeList, err)
	}
	archivedList, err := s.ListExplicitRules(kb1.ID, ExplicitRuleStatusArchived, "", "")
	if err != nil || len(archivedList) != 1 || archivedList[0].ID != r1.ID || !strings.Contains(archivedList[0].ArchiveReason, r2.ID) {
		t.Fatalf("expected r1 archived with replacement note, got %+v err=%v", archivedList, err)
	}

	// 5. 原地修订并归档
	updated, created, err := s.UpsertExplicitRule(kb1.ID, model.ExplicitRuleUpsertRequest{
		ID:       r2.ID,
		Module:   "开放接口",
		Title:    r2.Title,
		Rule:     "开放平台查询接口默认返回脱敏编号（后 4 位），全量字段需独立白名单审批。",
		Priority: 25,
	})
	if err != nil || created || updated.ID != r2.ID || updated.Priority != 25 {
		t.Fatalf("update rule failed: %+v created=%v err=%v", updated, created, err)
	}

	// 6. 重启恢复与 ID 计数同步校验
	reloaded := NewAppService(nil, NewAppStateStore(stateFile), nil, model.ServerConfig{UploadDir: dir})
	t.Cleanup(func() { _ = reloaded.Close() })
	r3, created, err := reloaded.UpsertExplicitRule(kb2.ID, model.ExplicitRuleUpsertRequest{
		Module: "费率计算",
		Title:  "订单净额口径",
		Rule:   "订单净额按实付金额减去优惠券抵扣额计算，四舍五入保留两位小数。",
	})
	if err != nil || !created || r3.ID == r1.ID || r3.ID == r2.ID {
		t.Fatalf("reloaded create rule collision or failure: %+v err=%v", r3, err)
	}

	// 7. 防过度注入与防跨系统串味护栏
	// 7a. 普通无知识库聊天 -> 零注入
	ctxNone, rulesNone, _, err := reloaded.BuildExplicitRulesContextForSources(model.ChatCompletionRequest{
		KnowledgeScope: KnowledgeScopeNone,
		Messages:       []model.ChatMessage{{Role: "user", Content: "Python dict 怎么排序"}},
	}, nil)
	if err != nil || ctxNone != "" || len(rulesNone) != 0 {
		t.Fatalf("expected zero injection for KnowledgeScopeNone, got ctx=%q rules=%d err=%v", ctxNone, len(rulesNone), err)
	}

	// 7b. 指定 kb1 -> 仅注入 kb1 活跃硬口径，绝不混入 kb2
	ctxKB1, rulesKB1, sourcesKB1, err := reloaded.BuildExplicitRulesContextForSources(model.ChatCompletionRequest{
		KnowledgeBaseID: kb1.ID,
		Messages:        []model.ChatMessage{{Role: "user", Content: "编号怎么脱敏"}},
	}, nil)
	if err != nil || len(rulesKB1) != 1 || rulesKB1[0].ID != r2.ID || len(sourcesKB1) != 1 {
		t.Fatalf("expected only kb1 active rule, got rules=%+v err=%v", rulesKB1, err)
	}
	if strings.Contains(ctxKB1, "订单净额") || !strings.Contains(ctxKB1, "编号脱敏口径") {
		t.Fatalf("kb1 explicit rules context contaminated or missing: %s", ctxKB1)
	}

	// 7c. 全库模式 -> 仅注入本次检索实际命中的知识库（此处仅命中 kb2），不把 kb1 串进来
	ctxAll, rulesAll, _, err := reloaded.BuildExplicitRulesContextForSources(model.ChatCompletionRequest{
		KnowledgeScope: KnowledgeScopeAll,
		Messages:       []model.ChatMessage{{Role: "user", Content: "订单净额怎么算"}},
	}, []map[string]string{{"knowledgeBaseId": kb2.ID}})
	if err != nil || len(rulesAll) != 1 || rulesAll[0].ID != r3.ID {
		t.Fatalf("expected only matched kb2 rule in all-scope mode, got rules=%+v err=%v", rulesAll, err)
	}
	if strings.Contains(ctxAll, "编号脱敏") || !strings.Contains(ctxAll, "订单净额") {
		t.Fatalf("all-scope context leaked unrelated kb1 rule: %s", ctxAll)
	}

	// 8. 活跃条目上限护栏（50 条上限，且满额时仍允许用 supersedesId 原地替换）
	kbCap, err := reloaded.CreateKnowledgeBase(model.KnowledgeBaseInput{Name: "上限测试库"})
	if err != nil {
		t.Fatalf("create cap kb: %v", err)
	}
	var firstRuleID string
	for i := 0; i < maxActiveExplicitRulesPerKB; i++ {
		rule, _, err := reloaded.UpsertExplicitRule(kbCap.ID, model.ExplicitRuleUpsertRequest{
			Title: fmt.Sprintf("规则-%d", i+1),
			Rule:  fmt.Sprintf("这是第 %d 条硬口径。", i+1),
		})
		if err != nil {
			t.Fatalf("fill cap %d failed: %v", i, err)
		}
		if i == 0 {
			firstRuleID = rule.ID
		}
	}
	if _, _, err := reloaded.UpsertExplicitRule(kbCap.ID, model.ExplicitRuleUpsertRequest{
		Title: "第51条",
		Rule:  "应触发上限保护",
	}); err == nil {
		t.Fatal("expected 51st active rule to be rejected")
	}
	if _, _, err := reloaded.UpsertExplicitRule(kbCap.ID, model.ExplicitRuleUpsertRequest{
		Title:        "替换第1条",
		Rule:         "满额时通过 supersedesId 替换应成功",
		SupersedesID: firstRuleID,
	}); err != nil {
		t.Fatalf("expected atomic supersede at cap to succeed, got %v", err)
	}
}
