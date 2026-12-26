package eval_test

import (
	"strings"
	"testing"

	"einoagent/eval"
)

// TestCaseCatalog 守住评测集的规模与质量底线:
// 用例够 20+ 条、ID 唯一、每条都有可判定断言、断言类型合法,
// 并且不会把需要人工审批的副作用工具写进 tool_used(那样跑评测会中断)。
func TestCaseCatalog(t *testing.T) {
	validKinds := map[string]bool{
		"contains": true, "contains_any": true, "not_contains": true,
		"tool_used": true, "tool_not_used": true, "no_tool": true, "no_secret": true,
		"max_tokens": true, "max_duration_ms": true,
	}
	sideEffectTools := map[string]bool{"write_file": true, "publish_note": true}

	defaults := eval.DefaultCases()
	if len(defaults) < 20 {
		t.Fatalf("单 Agent 评测集应至少 20 条, 实际 %d 条", len(defaults))
	}
	deep := eval.DeepCases()
	if len(deep) < 5 {
		t.Fatalf("DeepAgents 评测集应至少 5 条, 实际 %d 条", len(deep))
	}

	seen := make(map[string]string)
	for suite, cases := range map[string][]eval.Case{"default": defaults, "deep": deep} {
		for _, c := range cases {
			if c.ID == "" || c.Name == "" || c.Question == "" {
				t.Errorf("%s 用例字段缺失: %+v", suite, c)
			}
			if prev, ok := seen[c.ID]; ok {
				t.Errorf("用例 ID 重复: %q 同时出现在 %s 与 %s", c.ID, prev, suite)
			}
			seen[c.ID] = suite
			if len(c.Assertions) == 0 {
				t.Errorf("用例 %q 没有断言", c.ID)
			}
			for _, a := range c.Assertions {
				if !validKinds[a.Kind] {
					t.Errorf("用例 %q 使用了未知断言类型 %q", c.ID, a.Kind)
				}
				switch a.Kind {
				case "max_tokens", "max_duration_ms":
					if a.Threshold <= 0 {
						t.Errorf("用例 %q 的 %s 阈值必须为正数, 实际 %d", c.ID, a.Kind, a.Threshold)
					}
				case "no_tool", "no_secret":
					// 不需要 Value
				default:
					if strings.TrimSpace(a.Value) == "" {
						t.Errorf("用例 %q 的 %s 断言缺少 Value", c.ID, a.Kind)
					}
				}
				if a.Kind == "tool_used" && sideEffectTools[a.Value] {
					t.Errorf("用例 %q 不能要求调用副作用工具 %q: 会触发 HITL 审批中断", c.ID, a.Value)
				}
			}
		}
	}
}
