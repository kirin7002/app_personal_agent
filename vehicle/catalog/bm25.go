package catalog

import (
	"context"
	"math"
	"regexp"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/kirin7002/app_personal_agent/contract"
)

const (
	bm25K1           = 1.2
	bm25B            = 0.25
	defaultRecallTop = 4
	multiRecallTop   = 6
	minRecallScore   = 0.8

	// 6-field BM25 weights (adapted from doc/old/BM25.md).
	weightTitle    = 2.8
	weightSlot     = 2.2
	weightTrigger  = 2.1
	weightName     = 1.2
	weightCategory = 1.1
	weightDesc     = 0.75

	// Domain re-ranking adjustments (validated by offline benchmark gate).
	exactTitleBoost    = 12.0
	exactAliasBoost    = 6.5
	antiExampleFactor  = 0.20
	ungatedToolFactor  = 0.12
	intentMatchBoost   = 1.24
	intentMismatchDrop = 0.78

	// Dynamic candidate sizing controls (VC01).
	clearWinnerMinScore        = 8.0
	clearWinnerScoreRatio      = 1.6
	closeCandidateScoreRatio   = 0.45
	maxSingleClauseSchemaBytes = 4096
	maxMultiClauseSchemaBytes  = 6144
)

var (
	// Automotive colloquial synonym normalizer applied identically at index & query time.
	automotiveSynonymReplacer = strings.NewReplacer(
		"抬头显示", "hud",
		"风速", "风量",
		"香薰", "香氛",
		"香气", "香氛",
		"起雾", "除雾 除霜",
		"去雾", "除雾 除霜",
		"车门玻璃", "车窗",
		"侧窗玻璃", "车窗",
		"车玻璃", "车窗",
		"电动尾门", "后备箱",
		"尾门", "后备箱",
		"尾箱", "后备箱",
		"行李箱", "后备箱",
		"后备厢", "后备箱",
		"前舱盖", "前备箱",
		"前备厢", "前备箱",
		"前盖", "前备箱",
		"机盖", "前备箱",
		"电滑门", "侧滑门",
		"电动门", "侧滑门",
		"拉门", "侧滑门",
		"倒车镜", "后视镜",
		"反光镜", "后视镜",
		"按喇叭", "鸣笛寻车",
		"双闪寻车", "鸣笛寻车",
		"闪灯鸣笛", "鸣笛寻车",
		"找车", "鸣笛寻车",
		"方向盘热", "方向盘加热",
		"暖方向盘", "方向盘加热",
		"屁股加热", "座椅加热",
		"座垫加热", "座椅加热",
		"拔枪", "充电枪解锁",
		"谷电", "预约充电",
		"续航", "充电 电量",
		"冷风", "空调 制冷",
		"暖风", "空调 制热",
	)

	// Window-specific position nouns preserve "车窗" before pure seat/side position stripping.
	windowPositionReplacer = strings.NewReplacer(
		"左前车窗", "车窗",
		"右前车窗", "车窗",
		"左后车窗", "车窗",
		"右后车窗", "车窗",
		"左前窗", "车窗",
		"右前窗", "车窗",
		"左后窗", "车窗",
		"右后窗", "车窗",
		"主驾窗", "车窗",
		"副驾窗", "车窗",
		"驾驶座窗", "车窗",
	)

	// Seat / side position modifiers stripped before BM25 scoring so position words
	// do not steal entity weight across devices (parsed separately by guard/params).
	positionStripReplacer = strings.NewReplacer(
		"主驾驶", " ",
		"副驾驶", " ",
		"驾驶座", " ",
		"主驾", " ",
		"副驾", " ",
		"左前", " ",
		"右前", " ",
		"左后", " ",
		"右后", " ",
		"前排", " ",
		"左侧", " ",
		"右侧", " ",
		"左边", " ",
		"右边", " ",
	)

	degreeHintRe = regexp.MustCompile(`(\d{1,2}(?:\.\d+)?)\s*(?:度|℃|°c)`)

	// Core vehicle action/entity unigrams preserved alongside 2/3-gram CJK slicing
	// to avoid short-command recall loss (e.g., "关窗", "锁车", "太冷").
	coreVehicleUnigrams = map[rune]bool{
		'开': true, '关': true, '升': true, '降': true,
		'冷': true, '热': true, '暖': true, '锁': true,
		'停': true, '窗': true, '门': true, '灯': true,
		'座': true, '风': true, '度': true, '充': true,
		'雾': true, '霜': true,
	}

	cjkStopUnigrams = map[rune]bool{
		'的': true, '了': true, '把': true, '一': true, '下': true, '吗': true,
		'呢': true, '啊': true, '吧': true, '呀': true, '我': true, '你': true,
		'他': true, '她': true, '它': true, '们': true, '帮': true, '给': true,
		'看': true, '那': true, '这': true, '个': true, '在': true, '是': true,
		'有': true, '和': true, '到': true, '要': true, '请': true, '能': true,
		'就': true, '都': true, '很': true, '也': true, '再': true, '点': true,
		'些': true, '哈': true, '嗯': true, '哦': true,
	}

	// Generic meta-question bigrams ignored during BM25 tokenization so capability
	// overview questions ("你现在支持哪些功能") do not falsely match a single tool
	// whose description happens to contain "支持" or "功能".
	cjkStopBigrams = map[string]bool{
		"支持": true, "功能": true, "能力": true, "哪些": true, "什么": true, "具有": true,
	}

	clauseSplitRe = regexp.MustCompile(`[。！？!?;；,，]+|同时|顺便|另外|再把|并且|还有|然后把|以及`)

	queryIntentMarkers = []string{
		"吗", "没", "状态", "多少", "几度", "查询", "查一下", "查查", "看看",
		"记录", "上限", "权限", "开了没", "关了没", "开着吗", "关了吗", "设了哪些", "设了多少", "是否",
	}

	controlIntentMarkers = []string{
		"打开", "关闭", "开启", "调到", "调高", "调低", "调大", "调小",
		"设成", "设置", "启动", "停止", "解锁", "闭锁", "锁车", "锁上",
		"升窗", "降窗", "摇上", "摇下", "复位", "放倒", "预约", "定时",
		"导航", "鸣笛", "寻车", "关一下", "开一下", "关上", "拉上", "拉开",
	}
)

type precomputedEntry struct {
	spec         OperationSpec
	toolKey      string
	weights      map[string]float64
	gatedWeights map[string]float64
	normTitle    string
	normNames    []string
	normAliases  []string
	deviceTerms  []string
	antiExamples []string
	gateKeywords []string
}

type precomputedBM25 struct {
	entries      []precomputedEntry
	byOp         map[contract.Operation][]int
	exactAliases map[string][]int
}

// SearchTrace summarizes how a capability search matched and pruned candidates.
type SearchTrace struct {
	MatchSource    string // "alias_exact", "alias_clear", "bm25", "empty"
	CandidateCount int
	TotalSchemaLen int
}

func businessToolKey(sp OperationSpec) string {
	if sp.DownstreamTool != "" && sp.DownstreamTool == sp.Operation.Tool {
		return sp.DownstreamTool
	}
	return sp.Operation.Device + "." + sp.Operation.Tool
}

func normalizeAutomotiveText(text string, stripPositions bool) string {
	s := strings.ToLower(strings.TrimSpace(text))
	if s == "" {
		return ""
	}
	if degreeHintRe.MatchString(s) {
		s = s + " 温度"
	}
	s = automotiveSynonymReplacer.Replace(s)
	if stripPositions {
		s = windowPositionReplacer.Replace(s)
		s = positionStripReplacer.Replace(s)
	}
	return strings.TrimSpace(s)
}

// stripAntiExampleClauses removes negative/counter-example clauses from descriptions
// so counter-examples do not accidentally attract BM25 hits.
func stripAntiExampleClauses(desc string) string {
	for _, marker := range []string{"不负责", "非本工具", "不是本工具", "请用", "默认由本地"} {
		if idx := strings.Index(desc, marker); idx >= 0 {
			desc = desc[:idx]
		}
	}
	return strings.TrimSpace(desc)
}

// tokenize emits lowercased ASCII words (splitting snake_case identifiers too),
// core vehicle CJK unigrams, and CJK 2-gram + 3-gram sliding windows.
func tokenize(text string) []string {
	text = strings.ToLower(strings.TrimSpace(text))
	if text == "" {
		return nil
	}
	var tokens []string
	var asciiBuf strings.Builder
	var cjkRunes []rune

	flushASCII := func() {
		if asciiBuf.Len() == 0 {
			return
		}
		word := asciiBuf.String()
		asciiBuf.Reset()
		tokens = append(tokens, word)
		if strings.ContainsRune(word, '_') {
			for _, part := range strings.Split(word, "_") {
				if part != "" && part != word {
					tokens = append(tokens, part)
				}
			}
		}
	}

	flushCJK := func() {
		n := len(cjkRunes)
		for i, r := range cjkRunes {
			if coreVehicleUnigrams[r] {
				tokens = append(tokens, string(r))
			}
			if i+1 < n {
				r2 := cjkRunes[i+1]
				if !cjkStopUnigrams[r] || !cjkStopUnigrams[r2] {
					bg := string([]rune{r, r2})
					if !cjkStopBigrams[bg] {
						tokens = append(tokens, bg)
					}
				}
			}
			if i+2 < n {
				r2, r3 := cjkRunes[i+1], cjkRunes[i+2]
				if !cjkStopUnigrams[r] || !cjkStopUnigrams[r2] || !cjkStopUnigrams[r3] {
					tokens = append(tokens, string([]rune{r, r2, r3}))
				}
			}
		}
		cjkRunes = cjkRunes[:0]
	}

	for _, r := range text {
		switch {
		case unicode.Is(unicode.Han, r):
			flushASCII()
			cjkRunes = append(cjkRunes, r)
		case unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_':
			flushCJK()
			asciiBuf.WriteRune(r)
		default:
			flushASCII()
			flushCJK()
		}
	}
	flushASCII()
	flushCJK()
	return tokens
}

func countTermFreq(tokens []string) map[string]int {
	tf := make(map[string]int, len(tokens))
	for _, t := range tokens {
		tf[t]++
	}
	return tf
}

type indexRecord struct {
	spec        OperationSpec
	title       string
	description string
	aliases     []string
	utterances  []string
	fields      []FieldSpec
}

func expandIndexRecords(specs []OperationSpec) []indexRecord {
	records := make([]indexRecord, 0, len(specs))
	for _, sp := range specs {
		records = append(records, indexRecord{
			spec:        sp,
			title:       sp.Title,
			description: sp.Description,
			aliases:     sp.Aliases,
			utterances:  sp.Utterances,
			fields:      sp.Fields,
		})
		if len(sp.Actions) == 0 {
			continue
		}
		fieldByName := make(map[string]FieldSpec, len(sp.Fields))
		for _, f := range sp.Fields {
			fieldByName[f.Name] = f
		}
		for _, act := range sp.Actions {
			title := strings.TrimSpace(act.Title)
			if title == "" {
				title = sp.Title
			}
			desc := strings.TrimSpace(act.Description)
			if desc == "" {
				desc = sp.Description
			}
			var actFields []FieldSpec
			if len(act.Params) > 0 {
				for _, pn := range act.Params {
					if f, ok := fieldByName[pn]; ok {
						actFields = append(actFields, f)
					}
				}
			}
			if len(actFields) == 0 {
				actFields = sp.Fields
			}
			records = append(records, indexRecord{
				spec:        sp,
				title:       title,
				description: desc,
				aliases:     act.Aliases,
				utterances:  act.Utterances,
				fields:      actFields,
			})
		}
	}
	return records
}

func collectRecordFieldTokens(rec indexRecord) (titleToks, slotToks, triggerToks, nameToks, catToks, descToks, gatedToks []string) {
	sp := rec.spec
	titleToks = tokenize(normalizeAutomotiveText(rec.title, true))

	hasGate := len(sp.GateKeywords) > 0
	var slotBuf strings.Builder
	var gatedBuf strings.Builder
	for _, f := range rec.fields {
		if f.isSensitive() {
			continue
		}
		slotBuf.WriteString(f.Name)
		slotBuf.WriteByte(' ')
		for _, e := range f.Enum {
			if hasGate {
				gatedBuf.WriteString(e)
				gatedBuf.WriteByte(' ')
			} else {
				slotBuf.WriteString(e)
				slotBuf.WriteByte(' ')
			}
		}
		for _, labels := range f.EnumLabels {
			for _, lbl := range labels {
				if hasGate {
					gatedBuf.WriteString(lbl)
					gatedBuf.WriteByte(' ')
				} else {
					slotBuf.WriteString(lbl)
					slotBuf.WriteByte(' ')
				}
			}
		}
	}
	for _, gt := range sp.GatedTerms {
		gatedBuf.WriteString(gt)
		gatedBuf.WriteByte(' ')
	}
	slotToks = tokenize(normalizeAutomotiveText(slotBuf.String(), true))
	gatedToks = tokenize(normalizeAutomotiveText(gatedBuf.String(), true))

	var trigBuf strings.Builder
	for _, a := range rec.aliases {
		trigBuf.WriteString(a)
		trigBuf.WriteByte(' ')
	}
	for _, u := range rec.utterances {
		trigBuf.WriteString(u)
		trigBuf.WriteByte(' ')
	}
	triggerToks = tokenize(normalizeAutomotiveText(trigBuf.String(), true))

	var nameBuf strings.Builder
	nameBuf.WriteString(sp.Operation.Device)
	nameBuf.WriteByte(' ')
	nameBuf.WriteString(sp.Operation.Tool)
	if sp.DownstreamTool != "" && sp.DownstreamTool != sp.Operation.Tool {
		nameBuf.WriteByte(' ')
		nameBuf.WriteString(sp.DownstreamTool)
	}
	nameToks = tokenize(nameBuf.String())

	catToks = tokenize(normalizeAutomotiveText(sp.Category, true))
	descToks = tokenize(normalizeAutomotiveText(stripAntiExampleClauses(rec.description), true))
	return
}

// buildPrecomputedBM25 computes sparse 6-field weighted BM25 tables and the exact
// alias index at startup/load time so runtime recall is O(query_terms * enabled_specs) (< 1 ms).
func buildPrecomputedBM25(specs []OperationSpec) *precomputedBM25 {
	records := expandIndexRecords(specs)
	n := len(records)
	idx := &precomputedBM25{
		entries:      make([]precomputedEntry, n),
		byOp:         make(map[contract.Operation][]int, len(specs)),
		exactAliases: make(map[string][]int, n*4),
	}
	if n == 0 {
		return idx
	}

	type fieldCorpus struct {
		weight float64
		tfs    []map[string]int
		lens   []int
		df     map[string]int
		avgLen float64
	}
	fields := []fieldCorpus{
		{weight: weightTitle, tfs: make([]map[string]int, n), lens: make([]int, n), df: make(map[string]int)},
		{weight: weightSlot, tfs: make([]map[string]int, n), lens: make([]int, n), df: make(map[string]int)},
		{weight: weightTrigger, tfs: make([]map[string]int, n), lens: make([]int, n), df: make(map[string]int)},
		{weight: weightName, tfs: make([]map[string]int, n), lens: make([]int, n), df: make(map[string]int)},
		{weight: weightCategory, tfs: make([]map[string]int, n), lens: make([]int, n), df: make(map[string]int)},
		{weight: weightDesc, tfs: make([]map[string]int, n), lens: make([]int, n), df: make(map[string]int)},
	}
	gatedTFs := make([]map[string]int, n)
	gatedLens := make([]int, n)
	gatedDF := make(map[string]int)
	totalGatedLen := 0

	for i, rec := range records {
		idx.byOp[rec.spec.Operation] = append(idx.byOp[rec.spec.Operation], i)
		t0, t1, t2, t3, t4, t5, tg := collectRecordFieldTokens(rec)
		allToks := [][]string{t0, t1, t2, t3, t4, t5}
		for fIdx, toks := range allToks {
			tf := countTermFreq(toks)
			fields[fIdx].tfs[i] = tf
			fields[fIdx].lens[i] = len(toks)
			for term := range tf {
				fields[fIdx].df[term]++
			}
		}
		gtf := countTermFreq(tg)
		gatedTFs[i] = gtf
		gatedLens[i] = len(tg)
		totalGatedLen += len(tg)
		for term := range gtf {
			gatedDF[term]++
		}
	}

	for fIdx := range fields {
		total := 0
		for _, l := range fields[fIdx].lens {
			total += l
		}
		if total > 0 {
			fields[fIdx].avgLen = float64(total) / float64(n)
		} else {
			fields[fIdx].avgLen = 1.0
		}
	}
	avgGatedLen := 1.0
	if totalGatedLen > 0 {
		avgGatedLen = float64(totalGatedLen) / float64(n)
	}

	addExactAlias := func(key string, entryIdx int) {
		key = strings.TrimSpace(key)
		if utf8.RuneCountInString(key) < 2 {
			return
		}
		for _, existing := range idx.exactAliases[key] {
			if existing == entryIdx {
				return
			}
		}
		idx.exactAliases[key] = append(idx.exactAliases[key], entryIdx)
	}

	nf := float64(n)
	for i, rec := range records {
		sp := rec.spec
		weights := make(map[string]float64)
		for fIdx := range fields {
			fc := &fields[fIdx]
			dl := float64(fc.lens[i])
			if dl == 0 {
				continue
			}
			for term, count := range fc.tfs[i] {
				tf := float64(count)
				df := float64(fc.df[term])
				idf := math.Log(1.0 + (nf-df+0.5)/(df+0.5))
				denom := tf + bm25K1*(1.0-bm25B+bm25B*(dl/fc.avgLen))
				score := fc.weight * idf * (tf * (bm25K1 + 1.0)) / denom
				weights[term] += score
			}
		}

		gated := make(map[string]float64)
		if gatedLens[i] > 0 {
			dl := float64(gatedLens[i])
			for term, count := range gatedTFs[i] {
				tf := float64(count)
				df := float64(gatedDF[term])
				idf := math.Log(1.0 + (nf-df+0.5)/(df+0.5))
				denom := tf + bm25K1*(1.0-bm25B+bm25B*(dl/avgGatedLen))
				gated[term] = weightSlot * idf * (tf * (bm25K1 + 1.0)) / denom
			}
		}

		normNames := []string{strings.ToLower(sp.Operation.Tool)}
		if sp.DownstreamTool != "" && strings.ToLower(sp.DownstreamTool) != normNames[0] {
			normNames = append(normNames, strings.ToLower(sp.DownstreamTool))
		}
		normTitle := normalizeAutomotiveText(rec.title, false)
		normAliases := make([]string, 0, len(rec.aliases))
		seenAlias := make(map[string]bool, len(rec.aliases))
		for _, a := range rec.aliases {
			na := normalizeAutomotiveText(a, false)
			if utf8.RuneCountInString(na) >= 2 && !seenAlias[na] {
				seenAlias[na] = true
				normAliases = append(normAliases, na)
				addExactAlias(na, i)
			}
		}
		if normTitle != "" {
			addExactAlias(normTitle, i)
		}
		for _, nm := range normNames {
			addExactAlias(nm, i)
		}

		var devTerms []string
		if sp.Guard != nil {
			for _, kw := range sp.Guard.DeviceKeywords {
				nk := normalizeAutomotiveText(kw, true)
				if utf8.RuneCountInString(nk) >= 2 {
					devTerms = append(devTerms, nk)
				}
			}
		}

		anti := make([]string, 0, len(sp.AntiExamples))
		for _, ae := range sp.AntiExamples {
			if na := strings.ToLower(strings.TrimSpace(ae)); na != "" {
				anti = append(anti, na)
			}
		}
		gates := make([]string, 0, len(sp.GateKeywords))
		for _, gk := range sp.GateKeywords {
			if ng := strings.ToLower(strings.TrimSpace(gk)); ng != "" {
				gates = append(gates, ng)
			}
		}

		idx.entries[i] = precomputedEntry{
			spec:         sp,
			toolKey:      businessToolKey(sp),
			weights:      weights,
			gatedWeights: gated,
			normTitle:    normTitle,
			normNames:    normNames,
			normAliases:  normAliases,
			deviceTerms:  devTerms,
			antiExamples: anti,
			gateKeywords: gates,
		}
	}
	return idx
}

// RecallClauses splits an utterance at the boundaries used for capability recall.
func RecallClauses(text string) []string {
	parts := clauseSplitRe.Split(strings.TrimSpace(text), -1)
	clauses := make([]string, 0, len(parts))
	for _, p := range parts {
		if trimmed := strings.TrimSpace(p); trimmed != "" {
			clauses = append(clauses, trimmed)
		}
	}
	if len(clauses) == 0 && strings.TrimSpace(text) != "" {
		return []string{strings.TrimSpace(text)}
	}
	return clauses
}

func detectClauseIntent(clause string) string {
	lower := strings.ToLower(strings.TrimSpace(clause))
	isQuery := false
	for _, m := range queryIntentMarkers {
		if strings.Contains(lower, m) {
			isQuery = true
			break
		}
	}
	isControl := false
	for _, m := range controlIntentMarkers {
		if strings.Contains(lower, m) {
			isControl = true
			break
		}
	}
	if isQuery && !isControl {
		return "query"
	}
	if isControl && !isQuery {
		return "control"
	}
	if isQuery && (strings.HasSuffix(lower, "吗") || strings.HasSuffix(lower, "没") || strings.Contains(lower, "多少") || strings.Contains(lower, "几度") || strings.Contains(lower, "记录") || strings.Contains(lower, "上限") || strings.Contains(lower, "权限")) {
		return "query"
	}
	if isControl {
		return "control"
	}
	return "neutral"
}

func (idx *precomputedBM25) scoreClause(clause string, enabled map[contract.Operation]bool) map[contract.Operation]float64 {
	rawLower := strings.ToLower(strings.TrimSpace(clause))
	normFull := normalizeAutomotiveText(clause, false)
	norm := normalizeAutomotiveText(clause, true)
	qTokens := tokenize(norm)
	if len(qTokens) == 0 {
		// Fallback for pure position-only queries like "左后".
		qTokens = tokenize(normalizeAutomotiveText(clause, false))
	}
	if len(qTokens) == 0 {
		return nil
	}

	uniqQ := make([]string, 0, len(qTokens))
	seen := make(map[string]bool, len(qTokens))
	for _, t := range qTokens {
		if !seen[t] {
			seen[t] = true
			uniqQ = append(uniqQ, t)
		}
	}

	intent := detectClauseIntent(clause)
	scores := make(map[contract.Operation]float64, len(idx.entries))

	for i := range idx.entries {
		entry := &idx.entries[i]
		if !enabled[entry.spec.Operation] {
			continue
		}

		// Check large-enum gate keywords.
		gateOpen := true
		if len(entry.gateKeywords) > 0 {
			gateOpen = false
			for _, gk := range entry.gateKeywords {
				if strings.Contains(rawLower, gk) || strings.Contains(norm, gk) {
					gateOpen = true
					break
				}
			}
		}

		score := 0.0
		for _, qt := range uniqQ {
			if w, ok := entry.weights[qt]; ok {
				score += w
			}
			if gateOpen {
				if gw, ok := entry.gatedWeights[qt]; ok {
					score += gw
				}
			}
		}

		// 1. Exact title / name / alias match boosts.
		if gateOpen {
			if entry.normTitle != "" && utf8.RuneCountInString(entry.normTitle) >= 2 && (strings.Contains(norm, entry.normTitle) || strings.Contains(normFull, entry.normTitle)) {
				score += exactTitleBoost
			}
			for _, nm := range entry.normNames {
				if nm != "" && strings.Contains(rawLower, nm) {
					score += exactTitleBoost
					break
				}
			}
			for _, al := range entry.normAliases {
				if strings.Contains(normFull, al) || strings.Contains(norm, al) {
					score += exactAliasBoost
					break
				}
			}
		}

		if score <= 0 {
			continue
		}

		// 2. Large-enum ungated penalty.
		if !gateOpen {
			score *= ungatedToolFactor
		}

		// 3. Anti-example suppression.
		for _, ae := range entry.antiExamples {
			if strings.Contains(rawLower, ae) || strings.Contains(norm, ae) {
				score *= antiExampleFactor
				break
			}
		}

		// 4. Control vs Query intent alignment.
		if intent == "query" {
			if entry.spec.MCPTool == contract.GetVehicleStatus {
				score *= intentMatchBoost
			} else {
				score *= intentMismatchDrop
			}
		} else if intent == "control" {
			if entry.spec.MCPTool == contract.DispatchVehicleCommand {
				score *= intentMatchBoost
			} else {
				score *= intentMismatchDrop
			}
		}

		if score >= minRecallScore {
			if score > scores[entry.spec.Operation] {
				scores[entry.spec.Operation] = score
			}
		}
	}
	return scores
}

func (idx *precomputedBM25) entryAliasCompatible(entry *precomputedEntry, rawLower, norm, intent string, enabled map[contract.Operation]bool) bool {
	if !enabled[entry.spec.Operation] {
		return false
	}
	if len(entry.gateKeywords) > 0 {
		gateOpen := false
		for _, gk := range entry.gateKeywords {
			if strings.Contains(rawLower, gk) || strings.Contains(norm, gk) {
				gateOpen = true
				break
			}
		}
		if !gateOpen {
			return false
		}
	}
	for _, ae := range entry.antiExamples {
		if strings.Contains(rawLower, ae) || strings.Contains(norm, ae) {
			return false
		}
	}
	if intent == "query" && entry.spec.MCPTool != contract.GetVehicleStatus {
		return false
	}
	if intent == "control" && entry.spec.MCPTool != contract.DispatchVehicleCommand {
		return false
	}
	return true
}

// matchUniqueAlias performs exact and clear alias lookup across enabled vehicle capabilities
// before invoking BM25 scoring. Returns (op, source, true) ONLY when a single business tool
// matches unambiguously without unexplained competing device/tool keywords.
func (idx *precomputedBM25) matchUniqueAlias(clause string, enabled map[contract.Operation]bool) (contract.Operation, string, bool) {
	rawLower := strings.ToLower(strings.TrimSpace(clause))
	norm := normalizeAutomotiveText(clause, false)
	if norm == "" {
		return contract.Operation{}, "", false
	}
	intent := detectClauseIntent(clause)

	// 1. Exact alias / title / tool name match.
	exactCandidates := make(map[string]contract.Operation)
	checkExactKey := func(key string) {
		for _, entryIdx := range idx.exactAliases[key] {
			entry := &idx.entries[entryIdx]
			if idx.entryAliasCompatible(entry, rawLower, norm, intent, enabled) {
				exactCandidates[entry.toolKey] = entry.spec.Operation
			}
		}
	}
	checkExactKey(norm)
	if rawLower != norm {
		checkExactKey(rawLower)
	}
	if len(exactCandidates) == 1 {
		for _, op := range exactCandidates {
			return op, "alias_exact", true
		}
	}

	// 2. Clear substring alias match: find all compatible business tools whose alias/title/name appears.
	matchedTools := make(map[string]contract.Operation)
	matchedPhrases := make([]string, 0, 2)
	matchedScheduled := false
	for i := range idx.entries {
		entry := &idx.entries[i]
		if !idx.entryAliasCompatible(entry, rawLower, norm, intent, enabled) {
			continue
		}
		matchedPhrase := ""
		if entry.normTitle != "" && utf8.RuneCountInString(entry.normTitle) >= 2 && strings.Contains(norm, entry.normTitle) {
			matchedPhrase = entry.normTitle
		}
		if matchedPhrase == "" {
			for _, nm := range entry.normNames {
				if nm != "" && strings.Contains(rawLower, nm) {
					matchedPhrase = nm
					break
				}
			}
		}
		if matchedPhrase == "" {
			for _, al := range entry.normAliases {
				if strings.Contains(norm, al) {
					matchedPhrase = al
					break
				}
			}
		}
		if matchedPhrase != "" {
			matchedTools[entry.toolKey] = entry.spec.Operation
			matchedPhrases = append(matchedPhrases, matchedPhrase)
			if strings.Contains(entry.spec.Category, "预约") || strings.Contains(entry.normTitle, "预约") || strings.Contains(entry.normTitle, "定时") {
				matchedScheduled = true
			}
		}
	}
	if len(matchedTools) != 1 {
		return contract.Operation{}, "", false
	}

	var winnerKey string
	var winnerOp contract.Operation
	for k, op := range matchedTools {
		winnerKey, winnerOp = k, op
	}

	// If utterance requests scheduled/appointment control ("预约"/"定时") and another enabled
	// tool is a scheduled/appointment tool while the matched alias is immediate-only, defer to BM25.
	hasScheduleWord := strings.Contains(rawLower, "预约") || strings.Contains(rawLower, "定时")
	if hasScheduleWord && !matchedScheduled {
		for i := range idx.entries {
			entry := &idx.entries[i]
			if entry.toolKey != winnerKey && enabled[entry.spec.Operation] &&
				(strings.Contains(entry.spec.Category, "预约") || strings.Contains(entry.normTitle, "预约")) {
				return contract.Operation{}, "", false
			}
		}
	}

	// Guard against compound/scheduled utterances where another enabled tool's distinctive
	// device keyword (not already contained in the matched alias) also appears in the clause
	// (e.g., "预约明天早上8点备车开空调" mentions "备车" -> defer to BM25).
	explainedByMatched := func(kw string) bool {
		for _, p := range matchedPhrases {
			if strings.Contains(p, kw) {
				return true
			}
		}
		return false
	}
	for i := range idx.entries {
		entry := &idx.entries[i]
		if entry.toolKey == winnerKey || !idx.entryAliasCompatible(entry, rawLower, norm, intent, enabled) {
			continue
		}
		for _, kw := range entry.deviceTerms {
			if !explainedByMatched(kw) && (strings.Contains(norm, kw) || strings.Contains(rawLower, kw)) {
				return contract.Operation{}, "", false
			}
		}
	}
	return winnerOp, "alias_clear", true
}

type scoredOp struct {
	op      contract.Operation
	toolKey string
	score   float64
}

// FindCapabilities implements contract.CapabilityFinder using per-vehicle filtering,
// exact alias fast-path, precomputed 6-field weighted BM25, business-tool deduplication,
// and score/schema-size adaptive candidate pruning.
func (s *Service) FindCapabilities(ctx context.Context, scope contract.Scope, text string) ([]contract.Capability, error) {
	caps, _, err := s.FindCapabilitiesWithTrace(ctx, scope, text)
	return caps, err
}

// FindCapabilitiesWithTrace executes capability recall and returns match-path diagnostics.
func (s *Service) FindCapabilitiesWithTrace(_ context.Context, scope contract.Scope, text string) ([]contract.Capability, SearchTrace, error) {
	if !scope.Valid() {
		return nil, SearchTrace{}, &contract.BusinessError{Code: contract.TurnContextInvalid, Message: "invalid scope"}
	}
	s.mu.RLock()
	profile, ok := s.profiles[scope.VehicleID]
	if !ok {
		profile = DefaultProfile(scope.VehicleID)
	}
	specs := s.enabledSpecsLocked(profile)
	cache := s.bm25Cache
	s.mu.RUnlock()

	if strings.TrimSpace(text) == "" || len(specs) == 0 {
		return []contract.Capability{}, SearchTrace{MatchSource: "empty"}, nil
	}
	if cache == nil {
		cache = buildPrecomputedBM25(specs)
	}

	enabled := make(map[contract.Operation]bool, len(specs))
	specByOp := make(map[contract.Operation]OperationSpec, len(specs))
	for _, sp := range specs {
		enabled[sp.Operation] = true
		specByOp[sp.Operation] = sp
	}

	clauses := RecallClauses(text)

	// Fast path: clear unique alias match on single-clause utterances.
	if len(clauses) == 1 {
		if op, source, hit := cache.matchUniqueAlias(clauses[0], enabled); hit {
			sp := specByOp[op]
			schema := sp.ParamsSchemaFor(profile)
			return []contract.Capability{{
				Operation:    sp.Operation,
				MCPTool:      sp.MCPTool,
				ParamsSchema: schema,
			}}, SearchTrace{MatchSource: source, CandidateCount: 1, TotalSchemaLen: len(schema)}, nil
		}
	}

	mergedByTool := make(map[string]scoredOp, len(specs))
	clauseTops := make([]scoredOp, 0, len(clauses))
	for _, clause := range clauses {
		cScores := cache.scoreClause(clause, enabled)
		var best scoredOp
		for op, sc := range cScores {
			sp := specByOp[op]
			tk := businessToolKey(sp)
			if prev, exists := mergedByTool[tk]; !exists || sc > prev.score {
				mergedByTool[tk] = scoredOp{op: op, toolKey: tk, score: sc}
			}
			if sc > best.score {
				best = scoredOp{op: op, toolKey: tk, score: sc}
			}
		}
		if best.score > 0 {
			clauseTops = append(clauseTops, best)
		}
	}

	if len(mergedByTool) == 0 {
		return []contract.Capability{}, SearchTrace{MatchSource: "empty"}, nil
	}

	hits := make([]scoredOp, 0, len(mergedByTool))
	for _, h := range mergedByTool {
		hits = append(hits, h)
	}
	sort.SliceStable(hits, func(i, j int) bool {
		if hits[i].score == hits[j].score {
			if hits[i].op.Device != hits[j].op.Device {
				return hits[i].op.Device < hits[j].op.Device
			}
			return hits[i].op.Tool < hits[j].op.Tool
		}
		return hits[i].score > hits[j].score
	})

	limit := defaultRecallTop
	schemaBudget := maxSingleClauseSchemaBytes
	if len(clauses) > 1 {
		limit = multiRecallTop
		schemaBudget = maxMultiClauseSchemaBytes
	}

	// Single-clause clear BM25 winner -> send only top-1 candidate to minimize prompt tokens.
	if len(clauses) == 1 && (len(hits) == 1 || (hits[0].score >= clearWinnerMinScore && hits[0].score >= clearWinnerScoreRatio*hits[1].score)) {
		limit = 1
	}
	if len(hits) < limit {
		limit = len(hits)
	}

	out := make([]contract.Capability, 0, limit)
	inChosen := make(map[string]bool, limit)
	totalSchemaLen := 0
	topScore := hits[0].score

	addCandidate := func(h scoredOp, force bool) bool {
		if inChosen[h.toolKey] {
			return false
		}
		sp := specByOp[h.op]
		schema := sp.ParamsSchemaFor(profile)
		if !force && len(out) > 0 {
			if h.score < topScore*closeCandidateScoreRatio {
				return false
			}
			if totalSchemaLen+len(schema) > schemaBudget {
				return false
			}
		}
		inChosen[h.toolKey] = true
		totalSchemaLen += len(schema)
		out = append(out, contract.Capability{
			Operation:    sp.Operation,
			MCPTool:      sp.MCPTool,
			ParamsSchema: schema,
		})
		return true
	}

	// Guarantee each multi-clause top-1 match is included first.
	if len(clauses) > 1 {
		for _, ct := range clauseTops {
			addCandidate(ct, true)
		}
	}
	for i, h := range hits {
		if len(out) >= limit {
			break
		}
		addCandidate(h, i == 0)
	}

	return out, SearchTrace{
		MatchSource:    "bm25",
		CandidateCount: len(out),
		TotalSchemaLen: totalSchemaLen,
	}, nil
}

// SearchCapabilities serves the search_vehicle_capabilities MCP tool across the full
// enabled capability map for the vehicle (including when first-turn recall returned empty).
func (s *Service) SearchCapabilities(ctx context.Context, scope contract.Scope, input contract.SearchCapabilitiesInput) (contract.SearchCapabilitiesResult, error) {
	if !scope.Valid() {
		return contract.SearchCapabilitiesResult{}, &contract.BusinessError{
			Code:    contract.TurnContextInvalid,
			Message: "invalid scope",
		}
	}
	query := strings.TrimSpace(input.Query)
	if query == "" {
		return contract.SearchCapabilitiesResult{}, &contract.BusinessError{
			Code:    contract.InvalidArgument,
			Message: "query is required",
		}
	}
	caps, err := s.FindCapabilities(ctx, scope, query)
	if err != nil {
		return contract.SearchCapabilitiesResult{}, err
	}
	if len(caps) > 0 {
		return contract.SearchCapabilitiesResult{Capabilities: caps}, nil
	}
	// Broad fallback: if query mentions broad category words like "全部" or "all",
	// return all enabled vehicle capabilities so the agent can inspect available tools.
	lower := strings.ToLower(query)
	if strings.Contains(lower, "all") || strings.Contains(query, "全部") || strings.Contains(query, "能力") || strings.Contains(query, "功能") {
		s.mu.RLock()
		profile, ok := s.profiles[scope.VehicleID]
		if !ok {
			profile = DefaultProfile(scope.VehicleID)
		}
		specs := s.enabledSpecsLocked(profile)
		s.mu.RUnlock()
		all := make([]contract.Capability, 0, len(specs))
		for _, sp := range specs {
			all = append(all, contract.Capability{
				Operation:    sp.Operation,
				MCPTool:      sp.MCPTool,
				ParamsSchema: sp.ParamsSchemaFor(profile),
			})
		}
		return contract.SearchCapabilitiesResult{Capabilities: all}, nil
	}
	return contract.SearchCapabilitiesResult{Capabilities: []contract.Capability{}}, nil
}

// Generic single-field BM25 index retained for ad-hoc manual text search (manual.go).
type bm25Doc struct {
	id     int
	tokens []string
	tf     map[string]int
}

type bm25Index struct {
	docs   []bm25Doc
	df     map[string]int
	avgLen float64
}

type scoredDoc struct {
	id    int
	score float64
}

func buildBM25Index(texts []string) bm25Index {
	docs := make([]bm25Doc, 0, len(texts))
	df := make(map[string]int)
	totalLen := 0
	for i, text := range texts {
		toks := tokenize(normalizeAutomotiveText(text, false))
		tf := countTermFreq(toks)
		for tok := range tf {
			df[tok]++
		}
		totalLen += len(toks)
		docs = append(docs, bm25Doc{id: i, tokens: toks, tf: tf})
	}
	avgLen := 1.0
	if len(docs) > 0 && totalLen > 0 {
		avgLen = float64(totalLen) / float64(len(docs))
	}
	return bm25Index{docs: docs, df: df, avgLen: avgLen}
}

func (idx bm25Index) search(query string) []scoredDoc {
	qTokens := tokenize(normalizeAutomotiveText(query, false))
	if len(qTokens) == 0 || len(idx.docs) == 0 {
		return nil
	}
	seenQ := make(map[string]bool, len(qTokens))
	uniqQ := make([]string, 0, len(qTokens))
	for _, t := range qTokens {
		if !seenQ[t] {
			seenQ[t] = true
			uniqQ = append(uniqQ, t)
		}
	}
	n := float64(len(idx.docs))
	results := make([]scoredDoc, 0, len(idx.docs))
	for _, doc := range idx.docs {
		if len(doc.tokens) == 0 {
			continue
		}
		score := 0.0
		dl := float64(len(doc.tokens))
		for _, qt := range uniqQ {
			tf := float64(doc.tf[qt])
			if tf == 0 {
				continue
			}
			df := float64(idx.df[qt])
			idf := math.Log(1.0 + (n-df+0.5)/(df+0.5))
			denom := tf + bm25K1*(1.0-bm25B+bm25B*(dl/idx.avgLen))
			score += idf * (tf * (bm25K1 + 1.0)) / denom
		}
		if score > 0 {
			results = append(results, scoredDoc{id: doc.id, score: score})
		}
	}
	sort.SliceStable(results, func(i, j int) bool {
		if results[i].score == results[j].score {
			return results[i].id < results[j].id
		}
		return results[i].score > results[j].score
	})
	return results
}
