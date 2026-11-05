package pipeline

import (
	"reflect"
	"strings"
	"sync"
	"testing"

	"memory-core/internal/domain"
)

const (
	wantPositive = domain.PolarityPositive
	wantNegative = domain.PolarityNegative
	wantText     = domain.LiteralText
	wantNumber   = domain.LiteralNumber
)

var (
	aliceEntity     = domain.EntityRef{ID: "ent-alice", Name: "Alice", Type: domain.EntityPerson}
	acmeEntity      = domain.EntityRef{ID: "ent-acme", Name: "Acme", Type: domain.EntityOrganization}
	bobEntity       = domain.EntityRef{ID: "ent-bob", Name: "Bob", Type: domain.EntityPerson}
	beijingEntity   = domain.EntityRef{ID: "ent-beijing", Name: "Beijing", Type: domain.EntityPlace}
	vimEntity       = domain.EntityRef{ID: "ent-vim", Name: "Vim", Type: domain.EntityProject}
	zhangSanEntity  = domain.EntityRef{ID: "ent-zhangsan", Name: "张三", Type: domain.EntityPerson}
	beijingZHEntity = domain.EntityRef{ID: "ent-beijing-zh", Name: "北京", Type: domain.EntityPlace}
)

type gazetteerFixture struct {
	ref     domain.EntityRef
	aliases []string
}

type wantCandidate struct {
	kind              domain.Kind
	predicate         string
	polarity          domain.Polarity
	subjectName       string
	subjectID         string
	subjectType       domain.EntityType
	objectLiteral     string
	objectLiteralType domain.LiteralType
	objectEntityName  string
	objectEntityID    string
	objectEntityType  domain.EntityType
	qualifiers        map[string]string
	text              string
}

type atomizerCase struct {
	name     string
	input    string
	entities []gazetteerFixture
	want     []wantCandidate
}

var ruleAtomizerCases = []atomizerCase{
	{
		name:  "en_prefer",
		input: "I prefer dark mode",
		want: []wantCandidate{{
			kind: domain.KindPreference, predicate: "prefers", polarity: wantPositive,
			subjectName: "user", objectLiteral: "dark mode", objectLiteralType: wantText,
			text: "I prefer dark mode",
		}},
	},
	{
		name:  "en_like",
		input: "I like green tea",
		want: []wantCandidate{{
			kind: domain.KindPreference, predicate: "likes", polarity: wantPositive,
			subjectName: "user", objectLiteral: "green tea", objectLiteralType: wantText,
			text: "I like green tea",
		}},
	},
	{
		name:  "en_love",
		input: "I love Rust",
		want: []wantCandidate{{
			kind: domain.KindPreference, predicate: "prefers", polarity: wantPositive,
			subjectName: "user", objectLiteral: "Rust", objectLiteralType: wantText,
			text: "I love Rust",
		}},
	},
	{
		name:  "en_enjoy",
		input: "I enjoy hiking",
		want: []wantCandidate{{
			kind: domain.KindPreference, predicate: "prefers", polarity: wantPositive,
			subjectName: "user", objectLiteral: "hiking", objectLiteralType: wantText,
			text: "I enjoy hiking",
		}},
	},
	{
		name:  "en_hate_negative",
		input: "I hate meetings",
		want: []wantCandidate{{
			kind: domain.KindPreference, predicate: "prefers", polarity: wantNegative,
			subjectName: "user", objectLiteral: "meetings", objectLiteralType: wantText,
			text: "I hate meetings",
		}},
	},
	{
		name:  "en_dislike_negative",
		input: "I dislike sugar",
		want: []wantCandidate{{
			kind: domain.KindPreference, predicate: "prefers", polarity: wantNegative,
			subjectName: "user", objectLiteral: "sugar", objectLiteralType: wantText,
			text: "I dislike sugar",
		}},
	},
	{
		name:  "en_favorite",
		input: "My favorite editor is Neovim",
		want: []wantCandidate{{
			kind: domain.KindPreference, predicate: "prefers", polarity: wantPositive,
			subjectName: "user", objectLiteral: "Neovim", objectLiteralType: wantText,
			text: "My favorite editor is Neovim",
		}},
	},
	{
		name:  "en_favourite",
		input: "My favourite colour is blue",
		want: []wantCandidate{{
			kind: domain.KindPreference, predicate: "prefers", polarity: wantPositive,
			subjectName: "user", objectLiteral: "blue", objectLiteralType: wantText,
			text: "My favourite colour is blue",
		}},
	},
	{
		name:  "zh_like",
		input: "我喜欢咖啡",
		want: []wantCandidate{{
			kind: domain.KindPreference, predicate: "likes", polarity: wantPositive,
			subjectName: "user", objectLiteral: "咖啡", objectLiteralType: wantText,
			text: "我喜欢咖啡",
		}},
	},
	{
		name:  "zh_prefer",
		input: "我更喜欢茶",
		want: []wantCandidate{{
			kind: domain.KindPreference, predicate: "prefers", polarity: wantPositive,
			subjectName: "user", objectLiteral: "茶", objectLiteralType: wantText,
			text: "我更喜欢茶",
		}},
	},
	{
		name:  "zh_dislike_negative",
		input: "我不喜欢加班",
		want: []wantCandidate{{
			kind: domain.KindPreference, predicate: "prefers", polarity: wantNegative,
			subjectName: "user", objectLiteral: "加班", objectLiteralType: wantText,
			text: "我不喜欢加班",
		}},
	},
	{
		name:  "zh_hate_negative",
		input: "我讨厌噪音",
		want: []wantCandidate{{
			kind: domain.KindPreference, predicate: "prefers", polarity: wantNegative,
			subjectName: "user", objectLiteral: "噪音", objectLiteralType: wantText,
			text: "我讨厌噪音",
		}},
	},
	{
		name:  "en_decided",
		input: "I decided to use SQLite",
		want: []wantCandidate{{
			kind: domain.KindDecision, predicate: "decided", polarity: wantPositive,
			subjectName: "user", objectLiteral: "use SQLite", objectLiteralType: wantText,
			text: "I decided to use SQLite",
		}},
	},
	{
		name:  "en_we_decided",
		input: "We decided to ship on Friday",
		want: []wantCandidate{{
			kind: domain.KindDecision, predicate: "decided", polarity: wantPositive,
			subjectName: "user", objectLiteral: "ship on Friday", objectLiteralType: wantText,
			text: "We decided to ship on Friday",
		}},
	},
	{
		name:  "en_go_with",
		input: "I'll go with Postgres",
		want: []wantCandidate{{
			kind: domain.KindDecision, predicate: "decided", polarity: wantPositive,
			subjectName: "user", objectLiteral: "Postgres", objectLiteralType: wantText,
			text: "I'll go with Postgres",
		}},
	},
	{
		name:  "en_lets_use",
		input: "Let's use Go",
		want: []wantCandidate{{
			kind: domain.KindDecision, predicate: "decided", polarity: wantPositive,
			subjectName: "user", objectLiteral: "Go", objectLiteralType: wantText,
			text: "Let's use Go",
		}},
	},
	{
		name:  "en_let_us_use",
		input: "Let us use Rust",
		want: []wantCandidate{{
			kind: domain.KindDecision, predicate: "decided", polarity: wantPositive,
			subjectName: "user", objectLiteral: "Rust", objectLiteralType: wantText,
			text: "Let us use Rust",
		}},
	},
	{
		name:  "zh_decided_adopt",
		input: "我决定采用SQLite",
		want: []wantCandidate{{
			kind: domain.KindDecision, predicate: "decided", polarity: wantPositive,
			subjectName: "user", objectLiteral: "SQLite", objectLiteralType: wantText,
			text: "我决定采用SQLite",
		}},
	},
	{
		name:  "zh_decided_plain",
		input: "我决定用Go",
		want: []wantCandidate{{
			kind: domain.KindDecision, predicate: "decided", polarity: wantPositive,
			subjectName: "user", objectLiteral: "用Go", objectLiteralType: wantText,
			text: "我决定用Go",
		}},
	},
	{
		name:  "zh_adopt_plain",
		input: "决定采用Postgres",
		want: []wantCandidate{{
			kind: domain.KindDecision, predicate: "decided", polarity: wantPositive,
			subjectName: "user", objectLiteral: "Postgres", objectLiteralType: wantText,
			text: "决定采用Postgres",
		}},
	},
	{
		name:  "zh_we_decided",
		input: "我们决定发布v1",
		want: []wantCandidate{{
			kind: domain.KindDecision, predicate: "decided", polarity: wantPositive,
			subjectName: "user", objectLiteral: "发布v1", objectLiteralType: wantText,
			text: "我们决定发布v1",
		}},
	},
	{
		name:  "en_need",
		input: "I need to call Alice tomorrow",
		want: []wantCandidate{{
			kind: domain.KindTask, predicate: "task", polarity: wantPositive,
			subjectName: "user", objectLiteral: "call Alice tomorrow", objectLiteralType: wantText,
			qualifiers: map[string]string{"date": "tomorrow"},
			text:       "I need to call Alice tomorrow",
		}},
	},
	{
		name:  "en_remind",
		input: "Remind me to buy milk",
		want: []wantCandidate{{
			kind: domain.KindTask, predicate: "task", polarity: wantPositive,
			subjectName: "user", objectLiteral: "buy milk", objectLiteralType: wantText,
			text: "Remind me to buy milk",
		}},
	},
	{
		name:  "en_todo",
		input: "TODO: write tests",
		want: []wantCandidate{{
			kind: domain.KindTask, predicate: "task", polarity: wantPositive,
			subjectName: "user", objectLiteral: "write tests", objectLiteralType: wantText,
			text: "TODO: write tests",
		}},
	},
	{
		name:  "zh_remember",
		input: "记得给妈妈打电话",
		want: []wantCandidate{{
			kind: domain.KindTask, predicate: "task", polarity: wantPositive,
			subjectName: "user", objectLiteral: "给妈妈打电话", objectLiteralType: wantText,
			text: "记得给妈妈打电话",
		}},
	},
	{
		name:  "zh_todo",
		input: "待办：提交报告",
		want: []wantCandidate{{
			kind: domain.KindTask, predicate: "task", polarity: wantPositive,
			subjectName: "user", objectLiteral: "提交报告", objectLiteralType: wantText,
			text: "待办：提交报告",
		}},
	},
	{
		name:  "en_need_number",
		input: "I need to buy 3 monitors",
		want: []wantCandidate{{
			kind: domain.KindTask, predicate: "task", polarity: wantPositive,
			subjectName: "user", objectLiteral: "buy 3 monitors", objectLiteralType: wantText,
			qualifiers: map[string]string{"number": "3"},
			text:       "I need to buy 3 monitors",
		}},
	},
	{
		name:  "en_fact",
		input: "The sky is blue",
		want: []wantCandidate{{
			kind: domain.KindFact, predicate: "is", polarity: wantPositive,
			subjectName: "The sky", objectLiteral: "blue", objectLiteralType: wantText,
			text: "The sky is blue",
		}},
	},
	{
		name:     "en_fact_resolved_subject",
		input:    "Alice is an engineer",
		entities: []gazetteerFixture{{ref: aliceEntity}},
		want: []wantCandidate{{
			kind: domain.KindFact, predicate: "is", polarity: wantPositive,
			subjectName: "Alice", subjectID: "ent-alice", subjectType: domain.EntityPerson,
			objectLiteral: "an engineer", objectLiteralType: wantText,
			text: "Alice is an engineer",
		}},
	},
	{
		name:  "en_fact_number",
		input: "The answer is 42",
		want: []wantCandidate{{
			kind: domain.KindFact, predicate: "is", polarity: wantPositive,
			subjectName: "The answer", objectLiteral: "42", objectLiteralType: wantNumber,
			qualifiers: map[string]string{"number": "42"},
			text:       "The answer is 42",
		}},
	},
	{
		name:  "en_fact_decimal",
		input: "The price is 19.99",
		want: []wantCandidate{{
			kind: domain.KindFact, predicate: "is", polarity: wantPositive,
			subjectName: "The price", objectLiteral: "19.99", objectLiteralType: wantNumber,
			qualifiers: map[string]string{"number": "19.99"},
			text:       "The price is 19.99",
		}},
	},
	{
		name:  "zh_fact",
		input: "北京是首都",
		want: []wantCandidate{{
			kind: domain.KindFact, predicate: "is", polarity: wantPositive,
			subjectName: "北京", objectLiteral: "首都", objectLiteralType: wantText,
			text: "北京是首都",
		}},
	},
	{
		name:  "zh_fact_date",
		input: "发布会是2026年11月5日",
		want: []wantCandidate{{
			kind: domain.KindFact, predicate: "is", polarity: wantPositive,
			subjectName: "发布会", objectLiteral: "2026年11月5日", objectLiteralType: wantText,
			qualifiers: map[string]string{"date": "2026年11月5日"},
			text:       "发布会是2026年11月5日",
		}},
	},
	{
		name:  "en_fact_date",
		input: "Meeting is tomorrow",
		want: []wantCandidate{{
			kind: domain.KindFact, predicate: "is", polarity: wantPositive,
			subjectName: "Meeting", objectLiteral: "tomorrow", objectLiteralType: wantText,
			qualifiers: map[string]string{"date": "tomorrow"},
			text:       "Meeting is tomorrow",
		}},
	},
	{
		name:     "rel_works",
		input:    "Alice works at Acme",
		entities: []gazetteerFixture{{ref: aliceEntity}, {ref: acmeEntity}},
		want: []wantCandidate{{
			kind: domain.KindFact, predicate: "works_at", polarity: wantPositive,
			subjectName: "Alice", subjectID: "ent-alice", subjectType: domain.EntityPerson,
			objectEntityName: "Acme", objectEntityID: "ent-acme", objectEntityType: domain.EntityOrganization,
			text: "Alice works at Acme",
		}},
	},
	{
		name:     "rel_lives",
		input:    "Bob lives in Beijing",
		entities: []gazetteerFixture{{ref: bobEntity}, {ref: beijingEntity}},
		want: []wantCandidate{{
			kind: domain.KindFact, predicate: "lives_in", polarity: wantPositive,
			subjectName: "Bob", subjectID: "ent-bob", subjectType: domain.EntityPerson,
			objectEntityName: "Beijing", objectEntityID: "ent-beijing", objectEntityType: domain.EntityPlace,
			text: "Bob lives in Beijing",
		}},
	},
	{
		name:     "rel_knows",
		input:    "Alice knows Bob",
		entities: []gazetteerFixture{{ref: aliceEntity}, {ref: bobEntity}},
		want: []wantCandidate{{
			kind: domain.KindFact, predicate: "knows", polarity: wantPositive,
			subjectName: "Alice", subjectID: "ent-alice", subjectType: domain.EntityPerson,
			objectEntityName: "Bob", objectEntityID: "ent-bob", objectEntityType: domain.EntityPerson,
			text: "Alice knows Bob",
		}},
	},
	{
		name:     "rel_uses",
		input:    "Bob uses Vim",
		entities: []gazetteerFixture{{ref: bobEntity}, {ref: vimEntity}},
		want: []wantCandidate{{
			kind: domain.KindFact, predicate: "uses", polarity: wantPositive,
			subjectName: "Bob", subjectID: "ent-bob", subjectType: domain.EntityPerson,
			objectEntityName: "Vim", objectEntityID: "ent-vim", objectEntityType: domain.EntityProject,
			text: "Bob uses Vim",
		}},
	},
	{
		name:  "rel_alias_case_insensitive",
		input: "ALICE works at acme corp",
		entities: []gazetteerFixture{
			{ref: aliceEntity, aliases: []string{"Al"}},
			{ref: acmeEntity, aliases: []string{"Acme Corp"}},
		},
		want: []wantCandidate{{
			kind: domain.KindFact, predicate: "works_at", polarity: wantPositive,
			subjectName: "Alice", subjectID: "ent-alice", subjectType: domain.EntityPerson,
			objectEntityName: "Acme", objectEntityID: "ent-acme", objectEntityType: domain.EntityOrganization,
			text: "ALICE works at acme corp",
		}},
	},
	{
		name:  "rel_alias_subject",
		input: "Al lives in Beijing",
		entities: []gazetteerFixture{
			{ref: aliceEntity, aliases: []string{"Al"}},
			{ref: beijingEntity},
		},
		want: []wantCandidate{{
			kind: domain.KindFact, predicate: "lives_in", polarity: wantPositive,
			subjectName: "Alice", subjectID: "ent-alice", subjectType: domain.EntityPerson,
			objectEntityName: "Beijing", objectEntityID: "ent-beijing", objectEntityType: domain.EntityPlace,
			text: "Al lives in Beijing",
		}},
	},
	{
		name:     "rel_zh_works",
		input:    "Alice在Acme工作",
		entities: []gazetteerFixture{{ref: aliceEntity}, {ref: acmeEntity}},
		want: []wantCandidate{{
			kind: domain.KindFact, predicate: "works_at", polarity: wantPositive,
			subjectName: "Alice", subjectID: "ent-alice", subjectType: domain.EntityPerson,
			objectEntityName: "Acme", objectEntityID: "ent-acme", objectEntityType: domain.EntityOrganization,
			text: "Alice在Acme工作",
		}},
	},
	{
		name:     "rel_zh_lives",
		input:    "张三住在北京",
		entities: []gazetteerFixture{{ref: zhangSanEntity}, {ref: beijingZHEntity}},
		want: []wantCandidate{{
			kind: domain.KindFact, predicate: "lives_in", polarity: wantPositive,
			subjectName: "张三", subjectID: "ent-zhangsan", subjectType: domain.EntityPerson,
			objectEntityName: "北京", objectEntityID: "ent-beijing-zh", objectEntityType: domain.EntityPlace,
			text: "张三住在北京",
		}},
	},
	{
		name:  "rel_unresolved_no_gazetteer",
		input: "Alice works at Acme",
		want: []wantCandidate{{
			kind: domain.KindNote, predicate: "note", polarity: wantPositive,
			subjectName: "user", objectLiteral: "Alice works at Acme", objectLiteralType: wantText,
			text: "Alice works at Acme",
		}},
	},
	{
		name:     "rel_unresolved_object",
		input:    "Alice works at UnknownCorp",
		entities: []gazetteerFixture{{ref: aliceEntity}},
		want: []wantCandidate{{
			kind: domain.KindNote, predicate: "note", polarity: wantPositive,
			subjectName: "user", objectLiteral: "Alice works at UnknownCorp", objectLiteralType: wantText,
			text: "Alice works at UnknownCorp",
		}},
	},
	{
		name:  "rel_unresolved_zh",
		input: "张三在未知公司工作",
		want: []wantCandidate{{
			kind: domain.KindNote, predicate: "note", polarity: wantPositive,
			subjectName: "user", objectLiteral: "张三在未知公司工作", objectLiteralType: wantText,
			text: "张三在未知公司工作",
		}},
	},
	{
		name:  "note_weather",
		input: "The weather looks nice",
		want: []wantCandidate{{
			kind: domain.KindNote, predicate: "note", polarity: wantPositive,
			subjectName: "user", objectLiteral: "The weather looks nice", objectLiteralType: wantText,
			text: "The weather looks nice",
		}},
	},
	{
		name:  "note_fix",
		input: "Fix the login bug",
		want: []wantCandidate{{
			kind: domain.KindNote, predicate: "note", polarity: wantPositive,
			subjectName: "user", objectLiteral: "Fix the login bug", objectLiteralType: wantText,
			text: "Fix the login bug",
		}},
	},
	{
		name:  "note_zh",
		input: "你好世界",
		want: []wantCandidate{{
			kind: domain.KindNote, predicate: "note", polarity: wantPositive,
			subjectName: "user", objectLiteral: "你好世界", objectLiteralType: wantText,
			text: "你好世界",
		}},
	},
	{
		name:  "note_why",
		input: "Why does this happen",
		want: []wantCandidate{{
			kind: domain.KindNote, predicate: "note", polarity: wantPositive,
			subjectName: "user", objectLiteral: "Why does this happen", objectLiteralType: wantText,
			text: "Why does this happen",
		}},
	},
	{
		name:  "note_words",
		input: "Just some random words",
		want: []wantCandidate{{
			kind: domain.KindNote, predicate: "note", polarity: wantPositive,
			subjectName: "user", objectLiteral: "Just some random words", objectLiteralType: wantText,
			text: "Just some random words",
		}},
	},
	{
		name:  "note_date",
		input: "Let's meet tomorrow",
		want: []wantCandidate{{
			kind: domain.KindNote, predicate: "note", polarity: wantPositive,
			subjectName: "user", objectLiteral: "Let's meet tomorrow", objectLiteralType: wantText,
			qualifiers: map[string]string{"date": "tomorrow"},
			text:       "Let's meet tomorrow",
		}},
	},
	{
		name:  "multi_en",
		input: "I prefer tea. I decided to use Go. TODO: write docs.",
		want: []wantCandidate{
			{
				kind: domain.KindPreference, predicate: "prefers", polarity: wantPositive,
				subjectName: "user", objectLiteral: "tea", objectLiteralType: wantText,
				text: "I prefer tea",
			},
			{
				kind: domain.KindDecision, predicate: "decided", polarity: wantPositive,
				subjectName: "user", objectLiteral: "use Go", objectLiteralType: wantText,
				text: "I decided to use Go",
			},
			{
				kind: domain.KindTask, predicate: "task", polarity: wantPositive,
				subjectName: "user", objectLiteral: "write docs", objectLiteralType: wantText,
				text: "TODO: write docs",
			},
		},
	},
	{
		name:  "multi_zh",
		input: "我喜欢咖啡。我决定采用SQLite。",
		want: []wantCandidate{
			{
				kind: domain.KindPreference, predicate: "likes", polarity: wantPositive,
				subjectName: "user", objectLiteral: "咖啡", objectLiteralType: wantText,
				text: "我喜欢咖啡",
			},
			{
				kind: domain.KindDecision, predicate: "decided", polarity: wantPositive,
				subjectName: "user", objectLiteral: "SQLite", objectLiteralType: wantText,
				text: "我决定采用SQLite",
			},
		},
	},
	{
		name:     "multi_mixed",
		input:    "我喜欢茶。Alice works at Acme",
		entities: []gazetteerFixture{{ref: aliceEntity}, {ref: acmeEntity}},
		want: []wantCandidate{
			{
				kind: domain.KindPreference, predicate: "likes", polarity: wantPositive,
				subjectName: "user", objectLiteral: "茶", objectLiteralType: wantText,
				text: "我喜欢茶",
			},
			{
				kind: domain.KindFact, predicate: "works_at", polarity: wantPositive,
				subjectName: "Alice", subjectID: "ent-alice", subjectType: domain.EntityPerson,
				objectEntityName: "Acme", objectEntityID: "ent-acme", objectEntityType: domain.EntityOrganization,
				text: "Alice works at Acme",
			},
		},
	},
	{
		name:  "multi_newline_semicolon",
		input: "I need to rest\nI like tea; The sky is blue",
		want: []wantCandidate{
			{
				kind: domain.KindTask, predicate: "task", polarity: wantPositive,
				subjectName: "user", objectLiteral: "rest", objectLiteralType: wantText,
				text: "I need to rest",
			},
			{
				kind: domain.KindPreference, predicate: "likes", polarity: wantPositive,
				subjectName: "user", objectLiteral: "tea", objectLiteralType: wantText,
				text: "I like tea",
			},
			{
				kind: domain.KindFact, predicate: "is", polarity: wantPositive,
				subjectName: "The sky", objectLiteral: "blue", objectLiteralType: wantText,
				text: "The sky is blue",
			},
		},
	},
	{
		name:  "multi_empty_segments",
		input: "Hello... I like tea",
		want: []wantCandidate{
			{
				kind: domain.KindNote, predicate: "note", polarity: wantPositive,
				subjectName: "user", objectLiteral: "Hello", objectLiteralType: wantText,
				text: "Hello",
			},
			{
				kind: domain.KindPreference, predicate: "likes", polarity: wantPositive,
				subjectName: "user", objectLiteral: "tea", objectLiteralType: wantText,
				text: "I like tea",
			},
		},
	},
	{
		name:  "empty_input",
		input: "",
		want:  nil,
	},
	{
		name:  "punctuation_only",
		input: "...!?;",
		want:  nil,
	},
	{
		name:  "date_iso_task",
		input: "I need to submit the report on 2026-11-05",
		want: []wantCandidate{{
			kind: domain.KindTask, predicate: "task", polarity: wantPositive,
			subjectName: "user", objectLiteral: "submit the report on 2026-11-05", objectLiteralType: wantText,
			qualifiers: map[string]string{"date": "2026-11-05"},
			text:       "I need to submit the report on 2026-11-05",
		}},
	},
	{
		name:  "date_next_week_preference",
		input: "I prefer the release next week",
		want: []wantCandidate{{
			kind: domain.KindPreference, predicate: "prefers", polarity: wantPositive,
			subjectName: "user", objectLiteral: "the release next week", objectLiteralType: wantText,
			qualifiers: map[string]string{"date": "next week"},
			text:       "I prefer the release next week",
		}},
	},
	{
		name:  "date_zh_decision",
		input: "我决定下周搬家",
		want: []wantCandidate{{
			kind: domain.KindDecision, predicate: "decided", polarity: wantPositive,
			subjectName: "user", objectLiteral: "下周搬家", objectLiteralType: wantText,
			qualifiers: map[string]string{"date": "下周"},
			text:       "我决定下周搬家",
		}},
	},
	{
		name:  "date_zh_task",
		input: "记得明天交报告",
		want: []wantCandidate{{
			kind: domain.KindTask, predicate: "task", polarity: wantPositive,
			subjectName: "user", objectLiteral: "明天交报告", objectLiteralType: wantText,
			qualifiers: map[string]string{"date": "明天"},
			text:       "记得明天交报告",
		}},
	},
	{
		name:  "number_and_date_task",
		input: "I need to buy 3 monitors tomorrow",
		want: []wantCandidate{{
			kind: domain.KindTask, predicate: "task", polarity: wantPositive,
			subjectName: "user", objectLiteral: "buy 3 monitors tomorrow", objectLiteralType: wantText,
			qualifiers: map[string]string{"date": "tomorrow", "number": "3"},
			text:       "I need to buy 3 monitors tomorrow",
		}},
	},
	{
		name:  "number_preference",
		input: "I prefer 2 apples",
		want: []wantCandidate{{
			kind: domain.KindPreference, predicate: "prefers", polarity: wantPositive,
			subjectName: "user", objectLiteral: "2 apples", objectLiteralType: wantText,
			qualifiers: map[string]string{"number": "2"},
			text:       "I prefer 2 apples",
		}},
	},
	{
		name:  "number_decision",
		input: "I decided to run 5 tests",
		want: []wantCandidate{{
			kind: domain.KindDecision, predicate: "decided", polarity: wantPositive,
			subjectName: "user", objectLiteral: "run 5 tests", objectLiteralType: wantText,
			qualifiers: map[string]string{"number": "5"},
			text:       "I decided to run 5 tests",
		}},
	},
	{
		name:  "date_iso_fact",
		input: "The deadline is 2026-11-05",
		want: []wantCandidate{{
			kind: domain.KindFact, predicate: "is", polarity: wantPositive,
			subjectName: "The deadline", objectLiteral: "2026-11-05", objectLiteralType: wantText,
			qualifiers: map[string]string{"date": "2026-11-05"},
			text:       "The deadline is 2026-11-05",
		}},
	},
}

// TestRuleAtomizerTable drives the rule atomizer over English and Chinese
// preference, decision, task, relation, fact, note, multi-sentence, date, and
// number cases. Every candidate is checked against the evidence and claim
// invariants, not only against the case-specific expectation.
func TestRuleAtomizerTable(t *testing.T) {
	if len(ruleAtomizerCases) < 30 {
		t.Fatalf("rule atomizer table has %d cases, want at least 30", len(ruleAtomizerCases))
	}

	for _, testCase := range ruleAtomizerCases {
		testCase := testCase
		t.Run(testCase.name, func(t *testing.T) {
			atomizer := NewAtomizer()
			if len(testCase.entities) > 0 {
				gazetteer := NewGazetteer()
				for _, entity := range testCase.entities {
					gazetteer.Add(entity.ref, entity.aliases...)
				}
				atomizer.Gazetteer = gazetteer
			}

			candidates := atomizer.Atomize(testCase.input)
			if len(candidates) != len(testCase.want) {
				t.Fatalf("candidate count = %d, want %d; candidates=%+v", len(candidates), len(testCase.want), candidates)
			}
			for i, candidate := range candidates {
				assertCandidateInvariants(t, testCase.input, i, candidate)
				assertCandidateWant(t, i, candidate, testCase.want[i])
			}

			event := domain.SourceEvent{ID: "evt-" + testCase.name, Content: testCase.input}
			sourced := atomizer.AtomizeSource(event)
			if len(sourced) != len(candidates) {
				t.Fatalf("AtomizeSource candidate count = %d, want %d", len(sourced), len(candidates))
			}
			for i := range sourced {
				if sourced[i].Evidence.SourceEventID != event.ID {
					t.Errorf("candidate %d source event id = %q, want %q", i, sourced[i].Evidence.SourceEventID, event.ID)
				}
				withoutID := candidates[i]
				withoutID.Evidence.SourceEventID = event.ID
				if !reflect.DeepEqual(sourced[i], withoutID) {
					t.Errorf("candidate %d from AtomizeSource = %+v, want %+v", i, sourced[i], withoutID)
				}
			}
		})
	}
}

// assertCandidateInvariants checks every candidate emitted for one input.
func assertCandidateInvariants(t *testing.T, input string, index int, candidate AtomCandidate) {
	t.Helper()

	if candidate.Text == "" {
		t.Errorf("candidate %d has empty text", index)
	}
	if candidate.Text != candidate.Evidence.Span {
		t.Errorf("candidate %d text = %q, want evidence span %q", index, candidate.Text, candidate.Evidence.Span)
	}
	if candidate.Evidence.Span == "" {
		t.Errorf("candidate %d has empty evidence span", index)
	}
	if !strings.Contains(input, candidate.Evidence.Span) {
		t.Errorf("candidate %d span %q is not a substring of input %q", index, candidate.Evidence.Span, input)
	}
	if candidate.Evidence.Start < 0 || candidate.Evidence.End > len(input) || candidate.Evidence.Start > candidate.Evidence.End {
		t.Errorf("candidate %d has invalid byte offsets [%d:%d] for input length %d",
			index, candidate.Evidence.Start, candidate.Evidence.End, len(input))
	} else if got := input[candidate.Evidence.Start:candidate.Evidence.End]; got != candidate.Evidence.Span {
		t.Errorf("candidate %d input[%d:%d] = %q, want span %q",
			index, candidate.Evidence.Start, candidate.Evidence.End, got, candidate.Evidence.Span)
	}
	if candidate.Trust != domain.TrustUser {
		t.Errorf("candidate %d trust = %q, want %q", index, candidate.Trust, domain.TrustUser)
	}
	if !candidate.Kind.Valid() {
		t.Errorf("candidate %d kind %q is invalid", index, candidate.Kind)
	}
	if err := candidate.Claim.Validate(); err != nil {
		t.Errorf("candidate %d claim validation failed: %v", index, err)
	}
	if candidate.Claim.Object.IsLiteral() && candidate.Claim.Object.IsEntity() {
		t.Errorf("candidate %d object has both literal and entity", index)
	}
	if candidate.Confidence < 0 || candidate.Confidence > 1 {
		t.Errorf("candidate %d confidence %v is outside 0..1", index, candidate.Confidence)
	}
	if candidate.Importance < 0 || candidate.Importance > 1 {
		t.Errorf("candidate %d importance %v is outside 0..1", index, candidate.Importance)
	}
}

// assertCandidateWant checks the case-specific expected fields.
func assertCandidateWant(t *testing.T, index int, got AtomCandidate, want wantCandidate) {
	t.Helper()

	if got.Kind != want.kind {
		t.Errorf("candidate %d kind = %q, want %q", index, got.Kind, want.kind)
	}
	if got.Claim.Predicate != want.predicate {
		t.Errorf("candidate %d predicate = %q, want %q", index, got.Claim.Predicate, want.predicate)
	}
	if got.Claim.Polarity != want.polarity {
		t.Errorf("candidate %d polarity = %q, want %q", index, got.Claim.Polarity, want.polarity)
	}
	if got.Claim.Subject.Name != want.subjectName {
		t.Errorf("candidate %d subject name = %q, want %q", index, got.Claim.Subject.Name, want.subjectName)
	}
	if got.Claim.Subject.ID != want.subjectID {
		t.Errorf("candidate %d subject id = %q, want %q", index, got.Claim.Subject.ID, want.subjectID)
	}
	if want.subjectType != "" && got.Claim.Subject.Type != want.subjectType {
		t.Errorf("candidate %d subject type = %q, want %q", index, got.Claim.Subject.Type, want.subjectType)
	}

	wantLiteral := want.objectLiteral != ""
	if got.Claim.Object.IsLiteral() != wantLiteral {
		t.Errorf("candidate %d object literal presence = %v, want %v", index, got.Claim.Object.IsLiteral(), wantLiteral)
	}
	if got.Claim.Object.Literal != want.objectLiteral {
		t.Errorf("candidate %d object literal = %q, want %q", index, got.Claim.Object.Literal, want.objectLiteral)
	}
	if wantLiteral && got.Claim.Object.LiteralType != want.objectLiteralType {
		t.Errorf("candidate %d object literal type = %q, want %q", index, got.Claim.Object.LiteralType, want.objectLiteralType)
	}

	wantEntity := want.objectEntityName != "" || want.objectEntityID != ""
	if got.Claim.Object.IsEntity() != wantEntity {
		t.Errorf("candidate %d object entity presence = %v, want %v", index, got.Claim.Object.IsEntity(), wantEntity)
	}
	if wantEntity {
		if got.Claim.Object.Entity == nil {
			t.Errorf("candidate %d object entity is nil", index)
		} else {
			if got.Claim.Object.Entity.Name != want.objectEntityName {
				t.Errorf("candidate %d object entity name = %q, want %q", index, got.Claim.Object.Entity.Name, want.objectEntityName)
			}
			if got.Claim.Object.Entity.ID != want.objectEntityID {
				t.Errorf("candidate %d object entity id = %q, want %q", index, got.Claim.Object.Entity.ID, want.objectEntityID)
			}
			if got.Claim.Object.Entity.Type != want.objectEntityType {
				t.Errorf("candidate %d object entity type = %q, want %q", index, got.Claim.Object.Entity.Type, want.objectEntityType)
			}
		}
	}

	if !reflect.DeepEqual(got.Claim.Qualifiers, want.qualifiers) {
		t.Errorf("candidate %d qualifiers = %v, want %v", index, got.Claim.Qualifiers, want.qualifiers)
	}
	if got.Text != want.text {
		t.Errorf("candidate %d text = %q, want %q", index, got.Text, want.text)
	}
}

// TestGazetteerAliasesAndConcurrency checks that Add and Resolve are safe to
// call concurrently and that lookups stay case-insensitive and alias-aware.
func TestGazetteerAliasesAndConcurrency(t *testing.T) {
	gazetteer := NewGazetteer()
	gazetteer.Add(aliceEntity, "Al", "alice")
	gazetteer.Add(acmeEntity, "Acme Corp")

	if ref, ok := gazetteer.Resolve("  alICE  "); !ok || ref != aliceEntity {
		t.Fatalf("case-insensitive resolve = %+v, %v; want %+v, true", ref, ok, aliceEntity)
	}
	if ref, ok := gazetteer.Resolve("acme corp"); !ok || ref != acmeEntity {
		t.Fatalf("alias resolve = %+v, %v; want %+v, true", ref, ok, acmeEntity)
	}
	if _, ok := gazetteer.Resolve("unknown"); ok {
		t.Fatal("unknown name resolved unexpectedly")
	}

	var wait sync.WaitGroup
	for i := 0; i < 8; i++ {
		ref := domain.EntityRef{
			ID:   "ent-concurrent-" + string(rune('a'+i)),
			Name: "Concurrent" + string(rune('A'+i)),
			Type: domain.EntityConcept,
		}
		wait.Add(1)
		go func() {
			defer wait.Done()
			gazetteer.Add(ref, "alias-"+ref.Name)
		}()
	}
	wait.Wait()

	for i := 0; i < 8; i++ {
		name := "concurrent" + string(rune('A'+i))
		if _, ok := gazetteer.Resolve(name); !ok {
			t.Errorf("concurrent entry %q did not resolve", name)
		}
	}
}
