package retrieval

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"memory-core/internal/domain"
	"memory-core/internal/store"
)

// The golden set is a fixed corpus plus a fixed query script. Expected ids are
// derived from the fixture specification below, never from a live retrieval
// run, so an ordering regression changes the actual sequence and fails loudly.
const (
	goldenNamespace  = "golden-ns"
	goldenAgentA     = "golden-agent-a"
	goldenAgentB     = "golden-agent-b"
	goldenAtomCount  = 200
	goldenQueryCount = 50
	goldenQueryPath  = "testdata/golden_queries.json"

	// goldenHalfLife is deliberately shorter than the default so the
	// decay-covered queries separate a one-day-old atom from a ninety-day-old
	// atom by a wide, deterministic margin.
	goldenHalfLife = 7 * 24 * time.Hour
)

// goldenNow is the single fixed clock for validity, expiry, and decay.
var goldenNow = time.Date(2026, 1, 15, 12, 0, 0, 0, time.UTC)

// goldenQuery is the committed, machine-consumed query contract. There are no
// prose snapshots: only the query, the lane, the cut-off, and expected ids.
type goldenQuery struct {
	Query       string   `json:"query"`
	Lane        string   `json:"lane"`
	K           int      `json:"k"`
	ExpectedIDs []string `json:"expected_ids"`
}

func TestGoldenSet(t *testing.T) {
	ctx := context.Background()
	s := newFTSStore(t)
	seedGoldenScope(t, s)
	seedGoldenFixture(t, s)

	// The fixture must be exactly 200 active atoms, not 199 and not 201.
	atoms, err := s.ListAtoms(ctx, store.AtomFilter{NamespaceID: goldenNamespace})
	if err != nil {
		t.Fatalf("list golden atoms: %v", err)
	}
	if len(atoms) != goldenAtomCount {
		t.Fatalf("fixture has %d active atoms, want %d", len(atoms), goldenAtomCount)
	}
	chineseAtoms := 0
	decayAtoms := 0
	texts := make(map[string]struct{}, len(atoms))
	for _, atom := range atoms {
		if atom.Status != domain.StatusActive {
			t.Fatalf("fixture atom %s status = %s, want active", atom.ID, atom.Status)
		}
		if _, duplicate := texts[atom.Text]; duplicate {
			t.Fatalf("fixture atom %s repeats text %q", atom.ID, atom.Text)
		}
		texts[atom.Text] = struct{}{}
		if strings.ContainsAny(atom.Text, "记忆规划搜索部署回滚") {
			chineseAtoms++
		}
		if atom.LastAccessed != nil && atom.AccessCount > 0 {
			decayAtoms++
		}
	}
	if chineseAtoms < 10 {
		t.Fatalf("fixture has %d Chinese atoms, want at least 10", chineseAtoms)
	}
	if decayAtoms < 10 {
		t.Fatalf("fixture has %d atoms with access statistics, want at least 10", decayAtoms)
	}
	assertGoldenEntityCoverage(t, s)

	queries := loadGoldenQueries(t)
	if len(queries) != goldenQueryCount {
		t.Fatalf("golden query file has %d entries, want %d", len(queries), goldenQueryCount)
	}
	entityQueries := 0
	hybridQueries := 0
	for _, q := range queries {
		if q.K <= 0 {
			t.Errorf("query %q lane=%s has k=%d, want positive", q.Query, q.Lane, q.K)
		}
		if len(q.ExpectedIDs) == 0 {
			t.Errorf("query %q lane=%s has no expected ids", q.Query, q.Lane)
		}
		switch q.Lane {
		case "fts":
		case "entity":
			entityQueries++
		case "hybrid":
			hybridQueries++
		default:
			t.Errorf("query %q has unknown lane %q", q.Query, q.Lane)
		}
	}
	if entityQueries < 10 {
		t.Fatalf("golden set has %d entity queries, want at least 10", entityQueries)
	}
	if hybridQueries < 10 {
		t.Fatalf("golden set has %d hybrid queries, want at least 10", hybridQueries)
	}

	fixedClock := func() time.Time { return goldenNow }
	ftsLane := NewFTSLane(s)
	ftsLane.Now = fixedClock
	entityLane := NewEntityLane(s)
	entityLane.Now = fixedClock
	hybrid := NewHybridSearcher(s)
	hybrid.FTS = ftsLane
	hybrid.Entity = entityLane

	scorer := NewDecayScorer(goldenHalfLife)
	scorer.Now = fixedClock

	first := executeGoldenQueries(t, queries, ftsLane, entityLane, hybrid, scorer)
	second := executeGoldenQueries(t, queries, ftsLane, entityLane, hybrid, scorer)
	for i := range queries {
		if !slices.Equal(first[i], second[i]) {
			t.Errorf("query %q lane=%s is not deterministic\n  first:  %v\n  second: %v",
				queries[i].Query, queries[i].Lane, first[i], second[i])
		}
	}
}

// loadGoldenQueries reads the committed machine-consumed contract. Unknown
// fields are rejected so prose snapshots cannot silently join the schema.
func loadGoldenQueries(t *testing.T) []goldenQuery {
	t.Helper()
	data, err := os.ReadFile(goldenQueryPath)
	if err != nil {
		t.Fatalf("read golden queries: %v", err)
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	var queries []goldenQuery
	if err := decoder.Decode(&queries); err != nil {
		t.Fatalf("decode golden queries: %v", err)
	}
	return queries
}

// executeGoldenQueries runs every query through its real lane and applies the
// fixed decay scorer where the lane's contract includes it. It returns the
// returned id sequence per query so the caller can compare two complete runs.
func executeGoldenQueries(
	t *testing.T,
	queries []goldenQuery,
	ftsLane *FTSLane,
	entityLane *EntityLane,
	hybrid *HybridSearcher,
	scorer *DecayScorer,
) [][]string {
	t.Helper()
	ctx := context.Background()
	sequences := make([][]string, len(queries))
	for i, q := range queries {
		filter := Filter{NamespaceID: goldenNamespace, Limit: q.K}
		var ids []string
		switch q.Lane {
		case "fts":
			hits, err := ftsLane.Search(ctx, q.Query, filter)
			if err != nil {
				t.Fatalf("query %q fts search: %v", q.Query, err)
			}
			for _, hit := range scorer.ApplyFTS(hits) {
				ids = append(ids, hit.Atom.ID)
			}
		case "entity":
			hits, err := entityLane.Search(ctx, q.Query, filter)
			if err != nil {
				t.Fatalf("query %q entity search: %v", q.Query, err)
			}
			for _, hit := range hits {
				ids = append(ids, hit.Atom.ID)
			}
		case "hybrid":
			hits, err := hybrid.Search(ctx, q.Query, filter)
			if err != nil {
				t.Fatalf("query %q hybrid search: %v", q.Query, err)
			}
			for _, hit := range scorer.Apply(hits) {
				ids = append(ids, hit.Atom.ID)
			}
		default:
			t.Fatalf("query %q has unknown lane %q", q.Query, q.Lane)
		}
		assertGoldenResult(t, q, ids)
		sequences[i] = ids
	}
	return sequences
}

// assertGoldenResult applies the golden contract: every expected id must be in
// the top K (recall@K == 1.0) and the expected ids must occur in the expected
// relative order. Extra ids are allowed. A mismatch prints expected vs actual
// ids plus recall@K so a ranking regression is readable in the test log.
func assertGoldenResult(t *testing.T, q goldenQuery, actual []string) {
	t.Helper()
	topK := actual
	if len(topK) > q.K {
		topK = topK[:q.K]
	}
	positions := make(map[string]int, len(topK))
	for i, id := range topK {
		if _, seen := positions[id]; !seen {
			positions[id] = i
		}
	}

	found := 0
	lastPosition := -1
	orderOK := true
	for _, id := range q.ExpectedIDs {
		position, ok := positions[id]
		if !ok {
			continue
		}
		found++
		if position < lastPosition {
			orderOK = false
		}
		lastPosition = position
	}
	recall := float64(found) / float64(len(q.ExpectedIDs))

	if found != len(q.ExpectedIDs) {
		t.Errorf("query %q lane=%s k=%d: recall@%d = %.2f, want 1.0\n  expected: %v\n  actual:   %v",
			q.Query, q.Lane, q.K, q.K, recall, q.ExpectedIDs, topK)
		return
	}
	if !orderOK {
		t.Errorf("query %q lane=%s k=%d: expected relative order violated\n  expected: %v\n  actual:   %v\n  recall@%d = %.2f",
			q.Query, q.Lane, q.K, q.ExpectedIDs, topK, q.K, recall)
	}
}

// seedGoldenScope creates the fixed namespace and both fixed agents through raw
// SQL: the store intentionally exposes no production namespace/agent write API.
func seedGoldenScope(t *testing.T, s *store.Store) {
	t.Helper()
	ctx := context.Background()
	now := goldenNow.UnixMicro()
	err := s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO namespaces (id, name, created_at) VALUES (?, ?, ?)`,
			goldenNamespace, goldenNamespace, now); err != nil {
			return err
		}
		for _, agentID := range []string{goldenAgentA, goldenAgentB} {
			if _, err := tx.ExecContext(ctx,
				`INSERT INTO agents (id, namespace_id, name, created_at) VALUES (?, ?, ?, ?)`,
				agentID, goldenNamespace, agentID, now); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("seed golden scope: %v", err)
	}
}

// seedGoldenFixture inserts the 200 atoms and then the entity graph. Atoms are
// inserted through the production write path so the FTS projection is built.
func seedGoldenFixture(t *testing.T, s *store.Store) {
	t.Helper()
	for i := 0; i < goldenAtomCount; i++ {
		atom := goldenFixtureAtom(i)
		stored := insertFTSAtom(t, s, atom)
		if stored.ID != atom.ID {
			t.Fatalf("inserted atom id = %s, want %s", stored.ID, atom.ID)
		}
	}
	seedGoldenGraph(t, s)
}

// assertGoldenEntityCoverage proves the fixture contains at least ten atoms
// linked to four or more entities, and that those entity hubs have one-hop
// edges, as required for the entity lane expansion.
func assertGoldenEntityCoverage(t *testing.T, s *store.Store) {
	t.Helper()
	ctx := context.Background()
	multiLinked := 0
	for g := 0; g < 10; g++ {
		atomID := goldenAtomID(103 + 4*g)
		links, err := s.ListAtomEntities(ctx, atomID)
		if err != nil {
			t.Fatalf("list entities for %s: %v", atomID, err)
		}
		if len(links) >= 4 {
			multiLinked++
		}
	}
	if multiLinked < 10 {
		t.Fatalf("fixture has %d atoms linked to 4+ entities, want at least 10", multiLinked)
	}
	for h := 0; h < 4; h++ {
		edges, err := s.ListEntityEdges(ctx, fmt.Sprintf("golden-hub-%d", h))
		if err != nil {
			t.Fatalf("list hub edges: %v", err)
		}
		if len(edges) == 0 {
			t.Fatalf("hub entity %d has no one-hop edges", h)
		}
	}
}

// goldenFixtureAtom specifies one atom. The switch ranges are the fixture
// layout: fts 000-099, entity 100-139, hybrid 140-179, decay 180-199.
func goldenFixtureAtom(i int) domain.Atom {
	var (
		text         string
		lastAccessed *time.Time
		accessCount  int64
	)
	switch {
	case i < 80:
		text = goldenEnglishText(i)
	case i < 100:
		text = goldenChineseText(i)
	case i < 140:
		text = goldenEntityText(i)
	case i < 180:
		text = goldenHybridText(i)
	default:
		text, lastAccessed, accessCount = goldenDecayText(i)
	}

	owner := goldenAgentA
	if i%2 == 1 {
		owner = goldenAgentB
	}
	return domain.Atom{
		ID:           goldenAtomID(i),
		NamespaceID:  goldenNamespace,
		OwnerAgent:   owner,
		Visibility:   domain.VisibilityNamespace,
		Kind:         domain.KindFact,
		Text:         text,
		Claim:        goldenClaim(),
		Evidence:     domain.Evidence{Span: text},
		Trust:        domain.TrustUser,
		Confidence:   0.9,
		Importance:   0.5,
		Status:       domain.StatusActive,
		RecordedAt:   goldenNow.Add(-48 * time.Hour),
		LastAccessed: lastAccessed,
		AccessCount:  accessCount,
	}
}

func goldenClaim() domain.Claim {
	return domain.Claim{
		Subject:   domain.EntityRef{Name: "GoldenSubject"},
		Predicate: "mentions",
		Object: domain.ClaimObject{
			Literal:     "value",
			LiteralType: domain.LiteralText,
		},
		Polarity: domain.PolarityPositive,
	}
}

func goldenAtomID(i int) string {
	return fmt.Sprintf("golden-atom-%03d", i)
}

// goldenEnglishText lays out twenty four-atom groups. The first three groups
// exercise an error code, an exact name, and a multi-token query; the rest are
// one unique query token per group. Slot frequency and length are chosen so
// BM25 must rank slot0 above slot1 above slot2.
func goldenEnglishText(i int) string {
	group := i / 4
	slot := i % 4
	switch group {
	case 0:
		return goldenEnglishTokenText("E5021", group, slot, i)
	case 1:
		return goldenEnglishTokenText("Zephyrine", group, slot, i)
	case 2:
		switch slot {
		case 0:
			return fmt.Sprintf("orionflux nebulaquartz orionflux nebulaquartz a%03d", i)
		case 1:
			return fmt.Sprintf("orionflux nebulaquartz a%03d", i)
		case 2:
			return fmt.Sprintf("orionflux nebulaquartz long02 f020 f021 f022 f023 f024 f025 f026 f027 f028 a%03d", i)
		default:
			return fmt.Sprintf("spare02 a%03d filler02", i)
		}
	default:
		return goldenEnglishTokenText(fmt.Sprintf("g%02dtoken", group), group, slot, i)
	}
}

func goldenEnglishTokenText(token string, group, slot, i int) string {
	switch slot {
	case 0:
		return fmt.Sprintf("%s %s %s %s a%03d", token, token, token, token, i)
	case 1:
		return fmt.Sprintf("%s %s note%02d a%03d", token, token, group, i)
	case 2:
		return fmt.Sprintf("%s long%02d f%02d0 f%02d1 f%02d2 f%02d3 f%02d4 f%02d5 f%02d6 f%02d7 f%02d8 a%03d",
			token, group, group, group, group, group, group, group, group, group, group, i)
	default:
		return fmt.Sprintf("spare%02d a%03d filler%02d", group, i, group)
	}
}

// goldenChineseText lays out five four-atom groups whose query is a two-rune
// word. The store tokenizes CJK runs into overlapping bigrams, so a two-rune
// query matches exactly one bigram token.
func goldenChineseText(i int) string {
	group := (i - 80) / 4
	slot := i % 4
	queries := []string{"记忆", "规划", "搜索", "部署", "回滚"}
	second := []string{"系统", "路线", "索引", "服务", "快照"}
	filler := []string{"持久", "存储", "架构", "检索", "排序", "融合", "衰减", "上下文", "证据"}
	token := queries[group]
	switch slot {
	case 0:
		return fmt.Sprintf("%s %s %s a%03d", token, token, token, i)
	case 1:
		return fmt.Sprintf("%s %s a%03d", token, second[group], i)
	case 2:
		return fmt.Sprintf("%s %s %s %s %s %s %s %s %s %s a%03d",
			token, filler[0], filler[1], filler[2], filler[3], filler[4],
			filler[5], filler[6], filler[7], filler[8], i)
	default:
		return fmt.Sprintf("spare%02d a%03d", group, i)
	}
}

// goldenEntityText is the text body for the ten entity groups. Entity queries
// ignore text ordering entirely: direct atoms come first by id, then one-hop
// neighbor atoms by id.
func goldenEntityText(i int) string {
	group := (i - 100) / 4
	slot := i % 4
	roles := []string{"primary", "support", "neighbor", "spare"}
	return fmt.Sprintf("entity%02d %s record a%03d", group, roles[slot], i)
}

// goldenHybridText gives each hybrid group two primary atoms whose FTS ranks
// are 1 and 2, plus one neighbor atom with no primary token. Fusion then has a
// fully specified order: primary0, primary1, neighbor.
func goldenHybridText(i int) string {
	group := (i - 140) / 4
	slot := i % 4
	tokens := []string{
		"novagrid", "quartzlab", "helixstore", "vectorforge", "atlascache",
		"emberflow", "cobaltpipe", "lumenindex", "borealsync", "tundraqueue",
	}
	neighbors := []string{
		"orionworks", "northfield", "eastharbor", "westforge", "upperstage",
		"lowerstage", "innerloop", "outerloop", "silverbay", "copperhill",
	}
	switch slot {
	case 0:
		return fmt.Sprintf("%s %s %s a%03d", tokens[group], tokens[group], tokens[group], i)
	case 1:
		return fmt.Sprintf("%s note a%03d", tokens[group], i)
	case 2:
		return fmt.Sprintf("%s record a%03d", neighbors[group], i)
	default:
		return fmt.Sprintf("spare%02d extra a%03d", group, i)
	}
}

// goldenDecayText lays out five four-atom groups. Slot 0 and slot 1 share the
// same token frequencies and document length, so their BM25 scores tie; only
// the decay multiplier can put the recent slot-1 atom ahead of the old slot-0
// atom. The old atom keeps the lower id, so a neutral scorer would incorrectly
// return it first.
func goldenDecayText(i int) (string, *time.Time, int64) {
	group := (i - 180) / 4
	slot := i % 4
	token := fmt.Sprintf("d%02dtoken", group)
	switch slot {
	case 0:
		old := goldenNow.Add(-90 * 24 * time.Hour)
		return fmt.Sprintf("%s %s z%02dold a%03d", token, token, group, i), &old, 5
	case 1:
		recent := goldenNow.Add(-24 * time.Hour)
		return fmt.Sprintf("%s %s z%02dnew a%03d", token, token, group, i), &recent, 5
	case 2:
		return fmt.Sprintf("d%02dother a%03d", group, i), nil, 0
	default:
		return fmt.Sprintf("d%02dspare a%03d", group, i), nil, 0
	}
}

// seedGoldenGraph inserts the entity graph used by the entity and hybrid
// queries, including ten atoms linked to four hub entities each.
func seedGoldenGraph(t *testing.T, s *store.Store) {
	t.Helper()
	created := goldenNow.Add(-48 * time.Hour)

	entityNames := []string{
		"AuroraTeam", "Acme Logistics", "BlueHarbor", "CedarWorks", "DeltaFoundry",
		"EvergreenLab", "FalconRidge", "GranitePeak", "HarborLight", "IronBridge",
	}
	neighborNames := []string{
		"NorthPier", "SouthYard", "EastGate", "WestMill", "UpperDeck",
		"LowerDeck", "InnerRing", "OuterRing", "SilverLake", "CopperField",
	}

	for g := 0; g < 10; g++ {
		primaryID := fmt.Sprintf("golden-ent-%02d", g)
		neighborID := fmt.Sprintf("golden-ent-n%02d", g)
		var aliases []string
		if g == 1 {
			aliases = []string{"AcmeL"}
		}
		insertTestEntity(t, s, domain.Entity{
			ID: primaryID, NamespaceID: goldenNamespace, Name: entityNames[g],
			Type: domain.EntityOrganization, Aliases: aliases,
			CreatedAt: created, UpdatedAt: created,
		})
		insertTestEntity(t, s, domain.Entity{
			ID: neighborID, NamespaceID: goldenNamespace, Name: neighborNames[g],
			Type:      domain.EntityOrganization,
			CreatedAt: created, UpdatedAt: created,
		})
		linkEntityAtom(t, s, goldenAtomID(100+4*g), primaryID)
		linkEntityAtom(t, s, goldenAtomID(101+4*g), primaryID)
		linkEntityAtom(t, s, goldenAtomID(102+4*g), neighborID)
		insertEntityEdge(t, s, fmt.Sprintf("golden-edge-%02d", g), goldenNamespace, primaryID, neighborID)
	}

	hubIDs := make([]string, 4)
	for h := 0; h < 4; h++ {
		hubIDs[h] = fmt.Sprintf("golden-hub-%d", h)
		insertTestEntity(t, s, domain.Entity{
			ID: hubIDs[h], NamespaceID: goldenNamespace, Name: fmt.Sprintf("Hub%02d", h),
			Type: domain.EntityConcept, CreatedAt: created, UpdatedAt: created,
		})
	}
	for g := 0; g < 10; g++ {
		atomID := goldenAtomID(103 + 4*g)
		for _, hubID := range hubIDs {
			linkEntityAtom(t, s, atomID, hubID)
		}
	}
	for h := 0; h < 4; h++ {
		insertEntityEdge(t, s, fmt.Sprintf("golden-hub-edge-%d", h), goldenNamespace,
			hubIDs[h], hubIDs[(h+1)%4])
	}

	hybridNames := []string{
		"NovaGrid", "QuartzLab", "HelixStore", "VectorForge", "AtlasCache",
		"EmberFlow", "CobaltPipe", "LumenIndex", "BorealSync", "TundraQueue",
	}
	hybridNeighbors := []string{
		"OrionWorks", "NorthField", "EastHarbor", "WestForge", "UpperStage",
		"LowerStage", "InnerLoop", "OuterLoop", "SilverBay", "CopperHill",
	}
	for g := 0; g < 10; g++ {
		primaryID := fmt.Sprintf("golden-hyb-%02d", g)
		neighborID := fmt.Sprintf("golden-hyb-n%02d", g)
		insertTestEntity(t, s, domain.Entity{
			ID: primaryID, NamespaceID: goldenNamespace, Name: hybridNames[g],
			Type: domain.EntityOrganization, CreatedAt: created, UpdatedAt: created,
		})
		insertTestEntity(t, s, domain.Entity{
			ID: neighborID, NamespaceID: goldenNamespace, Name: hybridNeighbors[g],
			Type: domain.EntityOrganization, CreatedAt: created, UpdatedAt: created,
		})
		linkEntityAtom(t, s, goldenAtomID(140+4*g), primaryID)
		linkEntityAtom(t, s, goldenAtomID(141+4*g), primaryID)
		linkEntityAtom(t, s, goldenAtomID(142+4*g), neighborID)
		insertEntityEdge(t, s, fmt.Sprintf("golden-hyb-edge-%02d", g), goldenNamespace, primaryID, neighborID)
	}
}
