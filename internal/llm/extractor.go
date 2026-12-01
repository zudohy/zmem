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
	// Operation refines an existing memory instead of inserting one:
	// "update" merges into ref_id (old version superseded), "delete" closes
	// ref_id's validity. Empty means a plain insert.
	Operation string `json:"operation,omitempty"`
	RefID     string `json:"ref_id,omitempty"`
	// FactClass marks the assertion as mutable system state ("state") or
	// durable knowledge ("evergreen"). Anything other than "state" is
	// normalized to evergreen.
	FactClass string `json:"fact_class,omitempty"`
}

type Result struct {
	Entities []Entity `json:"entities"`
	Edges    []Edge   `json:"edges"`
	Atoms    []Atom   `json:"atoms"`
}

// FactItem is one fact atom submitted for LLM classification.
type FactItem struct {
	ID   string `json:"id"`
	Text string `json:"text"`
}

// FactClassification is the model's verdict for one fact atom: "state" for
// mutable system state, anything else normalizes to evergreen.
type FactClassification struct {
	ID        string `json:"id"`
	FactClass string `json:"fact_class"`
}

const factClassifySystemPrompt = `你是 zmem 的事实分类器。判断每条断言描述的是可变的系统状态还是不变的领域知识。
规则：
- state：版本号、端口、路径配置、进程、地址、"当前"类陈述——会随系统演进改变的内容
- evergreen：设计原则、领域知识、偏好、因果规律——不随系统演进失效的内容
- 不确定时填 evergreen
必须输出纯 JSON 数组，不要输出 Markdown。`

// ClassifyFacts batch-classifies fact atoms as state or evergreen (V5.1 S1
// migration primary path). It issues one chat completion per call; the caller
// controls batch size.
func (e *Extractor) ClassifyFacts(ctx context.Context, items []FactItem) ([]FactClassification, error) {
	if e == nil {
		return nil, errors.New("llm: extractor is nil")
	}
	if len(items) == 0 {
		return nil, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	payload, err := json.Marshal(items)
	if err != nil {
		return nil, fmt.Errorf("llm: marshal classification items: %w", err)
	}
	body := map[string]any{
		"model":       e.config.Model,
		"temperature": 0,
		"messages": []map[string]string{
			{"role": "system", "content": factClassifySystemPrompt},
			{"role": "user", "content": "分类以下断言，输出 JSON 数组 [{\"id\":..., \"fact_class\":\"state 或 evergreen\"}]：\n" + string(payload)},
		},
	}
	requestBody, err := json.Marshal(body)
	if err != nil {
		return nil, fmt.Errorf("llm: marshal classification request: %w", err)
	}
	url := strings.TrimRight(e.config.BaseURL, "/") + "/chat/completions"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(requestBody))
	if err != nil {
		return nil, fmt.Errorf("llm: create request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+e.config.APIKey)
	resp, err := e.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("llm: request failed: %w", err)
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
		return nil, fmt.Errorf("llm: decode response: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		message := "classification failed"
		if envelope.Error != nil && envelope.Error.Message != "" {
			message = envelope.Error.Message
		}
		return nil, fmt.Errorf("llm: %s (status %d)", message, resp.StatusCode)
	}
	if len(envelope.Choices) == 0 {
		return nil, errors.New("llm: classification response has no choices")
	}
	content := stripJSONFences(envelope.Choices[0].Message.Content)
	var verdicts []FactClassification
	if err := json.Unmarshal([]byte(content), &verdicts); err != nil {
		return nil, fmt.Errorf("llm: decode classifications: %w", err)
	}
	return verdicts, nil
}

// stripJSONFences removes ```json / ``` fences around a model response.
func stripJSONFences(raw string) string {
	raw = strings.TrimSpace(raw)
	raw = strings.TrimPrefix(raw, "```json")
	raw = strings.TrimPrefix(raw, "```")
	raw = strings.TrimSuffix(raw, "```")
	return strings.TrimSpace(raw)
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
	return e.Decide(ctx, content, "", nil)
}

// Candidate is one existing memory the decision pass may refine or retire.
type Candidate struct {
	ID        string `json:"id"`
	Text      string `json:"text"`
	Predicate string `json:"predicate"`
}

// Decide extracts memories like Extract and additionally reconciles them
// with candidate memories: a returned atom may carry operation "update" or
// "delete" plus ref_id pointing at a candidate. today anchors relative
// dates (YYYY-MM-DD) so the model can fill valid_from/valid_to.
func (e *Extractor) Decide(ctx context.Context, content, today string, candidates []Candidate) (Result, error) {
	if e == nil {
		return Result{}, errors.New("llm: extractor is nil")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	userContent := userPrompt(content)
	if today != "" || len(candidates) > 0 {
		userContent = decisionPrompt(content, today, candidates)
	}
	body := map[string]any{
		"model":       e.config.Model,
		"temperature": 0,
		"messages": []map[string]string{
			{"role": "system", "content": systemPrompt},
			{"role": "user", "content": userContent},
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

// extractionConfidenceFloor rejects extraction candidates whose explicitly
// reported confidence is below it (V3.3 §2: <0.4 never enters the store).
const extractionConfidenceFloor = 0.4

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
		atom.Operation = strings.ToLower(strings.TrimSpace(atom.Operation))
		switch atom.Operation {
		case "insert", "update", "delete":
		default:
			atom.Operation = ""
		}
		atom.RefID = strings.TrimSpace(atom.RefID)
		if atom.Operation != "" && atom.RefID == "" {
			atom.Operation = ""
		}
		if atom.Text == "" || atom.Subject == "" || atom.Predicate == "" || atom.Object == "" {
			continue
		}
		if atom.Kind == "" {
			atom.Kind = "note"
		}
		// V3.3 §2 quality gate: an explicitly low-confidence candidate is
		// rejected here so it never reaches the store.
		if atom.Confidence > 0 && atom.Confidence < extractionConfidenceFloor {
			continue
		}
		// Only plain inserts must prove themselves against the source text;
		// update/delete operations act on existing memories instead.
		if atom.Operation == "" && (atom.SourceSpan == "" || !strings.Contains(content, atom.SourceSpan)) {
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

const systemPrompt = `你是 zmem 的中文记忆抽取器，参考 Graphiti 的实体和关系抽取方式。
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
      "valid_to": "YYYY-MM-DD 或空",
      "fact_class": "state 或 evergreen"
    }
  ]
}

规则：
1. atom 必须是一条可独立理解的断言，不要合并多个事实。
2. 只抽取长期有用的信息，不要抽取执行步骤或临时进度。
3. edge 只连接 entities 中出现的实体。
4. 时间不明确时留空。
5. 没有可抽取内容时返回空数组。
6. fact_class：断言描述可变的系统状态（版本号、端口、路径配置、进程、"当前"类陈述）填 "state"；描述不变的领域知识或设计原则填 "evergreen"；不确定时填 "evergreen"。

SOURCE:
` + content
}

func decisionPrompt(content, today string, candidates []Candidate) string {
	var b strings.Builder
	b.WriteString("今天是 ")
	if today == "" {
		today = time.Now().Format("2006-01-02")
	}
	b.WriteString(today)
	b.WriteString("。系统中已有的相关记忆如下（id | 谓词 | 内容）：\n")
	for _, candidate := range candidates {
		fmt.Fprintf(&b, "- %s | %s | %s\n", candidate.ID, candidate.Predicate, candidate.Text)
	}
	b.WriteString(`
请从下面的 SOURCE 中抽取 entities、edges 和 atoms，并与上面的已有记忆做决策。

输出结构（必须严格使用以下字段名）：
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
      "valid_to": "YYYY-MM-DD 或空",
      "fact_class": "state 或 evergreen",
      "operation": "update 或 delete（缺省表示新增）",
      "ref_id": "被更新或被废止的已有记忆 id"
    }
  ]
}

决策规则：
1. SOURCE 中的事实与某条已有记忆矛盾时，输出 operation="delete" + ref_id，valid_to 默认今天；
2. SOURCE 中的事实补全或修正某条已有记忆时，输出 operation="update" + ref_id，输出修正后的完整内容；
3. 无关或拿不准时输出新增 atom，不要乱挂 ref_id；
4. update/delete 的 source_span 可以为空；新增 atom 的 source_span 必须是原文精确子串；
5. 相对时间（"上周""下次发布前"）以今天为锚点换算成 YYYY-MM-DD。

SOURCE:
`)
	b.WriteString(content)
	return b.String()
}
