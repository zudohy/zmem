package llm

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"
)

type Config struct {
	BaseURL string
	APIKey  string
	Model   string
	Timeout time.Duration
	Always  bool
}

type Entity struct {
	Name    string `json:"name"`
	Type    string `json:"type"`
	Summary string `json:"summary,omitempty"`
}

type Edge struct {
	Source     string  `json:"source"`
	Target     string  `json:"target"`
	Relation   string  `json:"relation"`
	Fact       string  `json:"fact"`
	ValidFrom  string  `json:"valid_from,omitempty"`
	ValidTo    string  `json:"valid_to,omitempty"`
	Confidence float64 `json:"confidence,omitempty"`
}

type Atom struct {
	Text       string   `json:"text"`
	Kind       string   `json:"kind"`
	Subject    string   `json:"subject"`
	Predicate  string   `json:"predicate"`
	Object     string   `json:"object"`
	Topics     []string `json:"topics,omitempty"`
	SourceSpan string   `json:"source_span"`
	Confidence float64  `json:"confidence,omitempty"`
	Importance float64  `json:"importance,omitempty"`
	ValidFrom  string   `json:"valid_from,omitempty"`
	ValidTo    string   `json:"valid_to,omitempty"`
}

type Result struct {
	Entities []Entity `json:"entities"`
	Edges    []Edge   `json:"edges"`
	Atoms    []Atom   `json:"atoms"`
}

type Extractor struct {
	config Config
	client *http.Client
}

func FromEnv() (*Extractor, error) {
	base := strings.TrimSpace(os.Getenv("MEMORY_LLM_BASE_URL"))
	key := strings.TrimSpace(os.Getenv("MEMORY_LLM_API_KEY"))
	model := strings.TrimSpace(os.Getenv("MEMORY_LLM_MODEL"))
	if base == "" || key == "" || model == "" {
		return nil, nil
	}
	timeout := 45 * time.Second
	if raw := strings.TrimSpace(os.Getenv("MEMORY_LLM_TIMEOUT_SECONDS")); raw != "" {
		seconds, err := strconv.Atoi(raw)
		if err != nil || seconds <= 0 {
			return nil, fmt.Errorf("llm: invalid MEMORY_LLM_TIMEOUT_SECONDS")
		}
		timeout = time.Duration(seconds) * time.Second
	}
	always, _ := strconv.ParseBool(strings.TrimSpace(os.Getenv("MEMORY_LLM_ALWAYS")))
	return &Extractor{
		config: Config{BaseURL: base, APIKey: key, Model: model, Timeout: timeout, Always: always},
		client: &http.Client{Timeout: timeout},
	}, nil
}

func (e *Extractor) Always() bool {
	return e != nil && e.config.Always
}

func (e *Extractor) Extract(ctx context.Context, content string) (Result, error) {
	if e == nil {
		return Result{}, errors.New("llm: extractor is nil")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	body := map[string]any{
		"model":       e.config.Model,
		"temperature": 0,
		"messages": []map[string]string{
			{"role": "system", "content": systemPrompt},
			{"role": "user", "content": userPrompt(content)},
		},
	}
	payload, err := json.Marshal(body)
	if err != nil {
		return Result{}, fmt.Errorf("llm: marshal request: %w", err)
	}
	url := strings.TrimRight(e.config.BaseURL, "/") + "/chat/completions"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(payload))
	if err != nil {
		return Result{}, fmt.Errorf("llm: create request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+e.config.APIKey)
	resp, err := e.client.Do(req)
	if err != nil {
		return Result{}, fmt.Errorf("llm: request failed: %w", err)
	}
	defer resp.Body.Close()
	var envelope struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
		Error *struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&envelope); err != nil {
		return Result{}, fmt.Errorf("llm: decode response: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		message := "request failed"
		if envelope.Error != nil && strings.TrimSpace(envelope.Error.Message) != "" {
			message = envelope.Error.Message
		}
		return Result{}, fmt.Errorf("llm: %s (status %d)", message, resp.StatusCode)
	}
	if len(envelope.Choices) == 0 {
		return Result{}, errors.New("llm: empty response")
	}
	raw := stripCodeFence(envelope.Choices[0].Message.Content)
	var result Result
	if err := json.Unmarshal([]byte(raw), &result); err != nil {
		return Result{}, fmt.Errorf("llm: response is not valid JSON: %w", err)
	}
	validateResult(content, &result)
	return result, nil
}

func validateResult(content string, result *Result) {
	entities := make([]Entity, 0, len(result.Entities))
	seenEntities := map[string]struct{}{}
	for _, entity := range result.Entities {
		entity.Name = strings.TrimSpace(entity.Name)
		entity.Type = strings.TrimSpace(entity.Type)
		if entity.Name == "" {
			continue
		}
		key := strings.ToLower(entity.Name)
		if _, ok := seenEntities[key]; ok {
			continue
		}
		seenEntities[key] = struct{}{}
		entities = append(entities, entity)
	}
	result.Entities = entities
	atoms := make([]Atom, 0, len(result.Atoms))
	for _, atom := range result.Atoms {
		atom.Text = strings.TrimSpace(atom.Text)
		atom.Kind = strings.TrimSpace(atom.Kind)
		atom.Subject = strings.TrimSpace(atom.Subject)
		atom.Predicate = strings.TrimSpace(atom.Predicate)
		atom.Object = strings.TrimSpace(atom.Object)
		atom.SourceSpan = strings.TrimSpace(atom.SourceSpan)
		if atom.Text == "" || atom.Subject == "" || atom.Predicate == "" || atom.Object == "" {
			continue
		}
		if atom.Kind == "" {
			atom.Kind = "note"
		}
		if atom.SourceSpan == "" || !strings.Contains(content, atom.SourceSpan) {
			continue
		}
		atoms = append(atoms, atom)
	}
	result.Atoms = atoms
}

func stripCodeFence(raw string) string {
	raw = strings.TrimSpace(raw)
	raw = strings.TrimPrefix(raw, "```json")
	raw = strings.TrimPrefix(raw, "```")
	raw = strings.TrimSuffix(raw, "```")
	return strings.TrimSpace(raw)
}

const systemPrompt = `你是 memory-core 的中文记忆抽取器，参考 Graphiti 的实体和关系抽取方式。
只从用户输入或明确导入的项目资料中抽取长期有用的记忆。
忽略命令、工具日志、代码块、URL、临时状态、寒暄和重复内容。
不要从 assistant、tool、system 内容推断用户偏好。
必须输出纯 JSON，不要输出 Markdown。
文本、实体名和事实保持中文；技术标识保持原样。
每条 atom 的 source_span 必须是输入原文中的精确子串。
不确定时返回空数组，不要编造。`

func userPrompt(content string) string {
	return `请从下面的 source 中抽取 entities、edges 和 atoms。

输出结构：
{
  "entities": [
    {"name": "实体名", "type": "person|project|concept|tool|place|organization|other", "summary": "一句摘要"}
  ],
  "edges": [
    {"source": "实体A", "target": "实体B", "relation": "USES|PART_OF|DEPENDS_ON|RESPONSIBLE_FOR|RELATED_TO|CAUSES|CONTRADICTS", "fact": "关系事实", "valid_from": "YYYY-MM-DD 或空", "valid_to": "YYYY-MM-DD 或空", "confidence": 0.0}
  ],
  "atoms": [
    {
      "text": "可读的事实",
      "kind": "fact|preference|decision|task|event|note",
      "subject": "主语",
      "predicate": "关系",
      "object": "客体或值",
      "topics": ["主题"],
      "source_span": "原文中的精确子串",
      "confidence": 0.0,
      "importance": 0.0,
      "valid_from": "YYYY-MM-DD 或空",
      "valid_to": "YYYY-MM-DD 或空"
    }
  ]
}

规则：
1. atom 必须是一条可独立理解的断言，不要合并多个事实。
2. 只抽取长期有用的信息，不要抽取执行步骤或临时进度。
3. edge 只连接 entities 中出现的实体。
4. 时间不明确时留空。
5. 没有可抽取内容时返回空数组。

SOURCE:
` + content
}
