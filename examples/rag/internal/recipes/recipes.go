package recipes

import (
	"context"
	"fmt"
	"math"
	"sort"
	"strings"
	"sync"

	gobellim "github.com/KirillYuzh/Gobellim"
	"github.com/KirillYuzh/Gobellim/examples/rag/internal/lab"
	"github.com/KirillYuzh/Gobellim/knowledge"
)

// Chunk is one search result row: place in top, score and chunk text.
type Chunk struct {
	Rank  int     `json:"rank"`
	Score float64 `json:"score"`
	Text  string  `json:"text"`
}

type Recipe struct {
	Name        string `json:"name"`
	Description string `json:"description"`
	build       func(ctx context.Context, lab *lab.Lab) (knowledge.Retriever, error)
}

func List() []Recipe {
	withDense := func(build func(context.Context, *lab.Lab, knowledge.Retriever) (knowledge.Retriever, error)) func(context.Context, *lab.Lab) (knowledge.Retriever, error) {
		return func(ctx context.Context, lab *lab.Lab) (knowledge.Retriever, error) {
			return build(ctx, lab, lab.Dense("rust"))
		}
	}
	withHybrid := func(build func(context.Context, *lab.Lab, knowledge.Retriever) (knowledge.Retriever, error)) func(context.Context, *lab.Lab) (knowledge.Retriever, error) {
		return func(ctx context.Context, lab *lab.Lab) (knowledge.Retriever, error) {
			base, err := hybridRetriever(ctx, lab, "rust")
			if err != nil {
				return nil, err
			}
			return build(ctx, lab, base)
		}
	}
	return []Recipe{
		{
			Name:        "dense",
			Description: "Сравнивает вопрос с чанками по смыслу через эмбеддинги e5 и pgvector.\nВозвращает ближайшие по вектору фрагменты.",
			build: func(_ context.Context, lab *lab.Lab) (knowledge.Retriever, error) {
				return lab.Dense("rust"), nil
			},
		},
		{
			Name:        "contextual",
			Description: "К каждому чанку заранее добавлен контекст документа и раздела.\nПоиск идёт по обогащённому тексту.",
			build: func(_ context.Context, lab *lab.Lab) (knowledge.Retriever, error) {
				return lab.Dense("rust_context"), nil
			},
		},
		{
			Name:        "bm25",
			Description: "Ищет по точным словам и терминам без эмбеддингов.\nПолезен для имён, атрибутов и синтаксиса.",
			build: func(_ context.Context, lab *lab.Lab) (knowledge.Retriever, error) {
				return lab.BM25("rust")
			},
		},
		{
			Name:        "hybrid",
			Description: "Запускает BM25 и смысловой поиск.\nОбъединяет два списка по позициям (RRF).",
			build: func(ctx context.Context, lab *lab.Lab) (knowledge.Retriever, error) {
				return hybridRetriever(ctx, lab, "rust")
			},
		},
		{
			Name:        "rerank",
			Description: "Берёт гибридную выдачу и пересчитывает порядок.\nЛучшие совпадения поднимаются наверх.",
			build: withHybrid(func(_ context.Context, _ *lab.Lab, base knowledge.Retriever) (knowledge.Retriever, error) {
				return &rerankRetriever{inner: base, reranker: featureReranker{}}, nil
			}),
		},
		{
			Name:        "colbert",
			Description: "Сравнивает вопрос и чанки по отдельным токенам (MaxSim).\nУчитывает частичное совпадение слов.",
			build: withDense(func(_ context.Context, lab *lab.Lab, base knowledge.Retriever) (knowledge.Retriever, error) {
				return &rerankRetriever{inner: base, reranker: &maxSimReranker{emb: lab.Embedder()}, candidates: 6}, nil
			}),
		},
		{
			Name:        "rewrite",
			Description: "Переписывает вопрос в более поисковый вид.\nИщет по исходному и переписанному запросу.",
			build: withDense(func(_ context.Context, _ *lab.Lab, base knowledge.Retriever) (knowledge.Retriever, error) {
				return knowledge.Rewrite(knowledge.RewriteConfig{
					Retriever:    base,
					Rewriter:     rewriterFunc(func(_ context.Context, q string) (string, error) { return rewriteQuery(q), nil }),
					KeepOriginal: true,
				})
			}),
		},
		{
			Name:        "multiquery",
			Description: "Генерирует несколько вариантов вопроса.\nОбъединяет результаты всех запросов через RRF.",
			build: withHybrid(func(_ context.Context, _ *lab.Lab, base knowledge.Retriever) (knowledge.Retriever, error) {
				return knowledge.MultiQuery(knowledge.MultiQueryConfig{
					Retriever:    base,
					Expander:     expanderFunc(func(_ context.Context, q string) ([]string, error) { return multiQueries(q), nil }),
					KeepOriginal: true,
					MaxQueries:   4,
				})
			}),
		},
		{
			Name:        "hyde",
			Description: "Сначала пишет гипотетический ответ-документ.\nИщет чанки, похожие на этот текст.",
			build: withDense(func(_ context.Context, _ *lab.Lab, base knowledge.Retriever) (knowledge.Retriever, error) {
				return knowledge.HyDE(knowledge.HyDEConfig{
					Retriever:    base,
					Generator:    generatorFunc(func(_ context.Context, q string) (string, error) { return hypotheticalDoc(q), nil }),
					KeepOriginal: true,
				})
			}),
		},
		{
			Name:        "stepback",
			Description: "Отходит от деталей к более общему вопросу.\nИщет по общему и исходному запросу.",
			build: withDense(func(_ context.Context, _ *lab.Lab, base knowledge.Retriever) (knowledge.Retriever, error) {
				return knowledge.Rewrite(knowledge.RewriteConfig{
					Retriever:    base,
					Rewriter:     rewriterFunc(func(_ context.Context, q string) (string, error) { return stepBackQuery(q), nil }),
					KeepOriginal: true,
				})
			}),
		},
		{
			Name:        "decompose",
			Description: "Разбивает сложный вопрос на подвопросы.\nИщет по каждому и объединяет результаты.",
			build: withHybrid(func(_ context.Context, _ *lab.Lab, base knowledge.Retriever) (knowledge.Retriever, error) {
				return knowledge.Decompose(knowledge.DecomposeConfig{
					Retriever:    base,
					Decomposer:   decomposerFunc(func(_ context.Context, q string) ([]string, error) { return subQueries(q), nil }),
					KeepOriginal: true,
				})
			}),
		},
		{
			Name:        "selfquery",
			Description: "Вытаскивает из вопроса фильтр path: или title:.\nИщет с учётом этого фильтра.",
			build: withDense(func(_ context.Context, _ *lab.Lab, base knowledge.Retriever) (knowledge.Retriever, error) {
				return knowledge.SelfQuery(knowledge.SelfQueryConfig{
					Retriever:      base,
					Planner:        plannerFunc(func(_ context.Context, q string) (knowledge.QueryPlan, error) { return planQuery(q), nil }),
					AllowedFilters: []string{"path", "title"},
				})
			}),
		},
		{
			Name:        "metadata",
			Description: "Применяет фильтр path: или title: из вопроса напрямую.\nСмысловой поиск идёт только по подходящим чанкам.",
			build: func(_ context.Context, lab *lab.Lab) (knowledge.Retriever, error) {
				return &metadataRetriever{inner: lab.Dense("rust")}, nil
			},
		},
		{
			Name:        "route",
			Description: "Выбирает способ поиска по виду вопроса.\nИдентификаторы идут в BM25, обычный текст — в гибрид.",
			build: func(ctx context.Context, lab *lab.Lab) (knowledge.Retriever, error) {
				hybrid, err := hybridRetriever(ctx, lab, "rust")
				if err != nil {
					return nil, err
				}
				bm25, err := lab.BM25("rust")
				if err != nil {
					return nil, err
				}
				return knowledge.Route(knowledge.RouteConfig{
					Routes: map[string]knowledge.Retriever{"hybrid": hybrid, "bm25": bm25},
					Router: routerFunc(func(_ context.Context, q string) (string, error) {
						if looksLikeIdentifier(q) {
							return "bm25", nil
						}
						return "hybrid", nil
					}),
				})
			},
		},
		{
			Name:        "adaptive",
			Description: "Смотрит на длину вопроса.\nКороткий ищет словами, длинный — гибридом.",
			build: func(ctx context.Context, lab *lab.Lab) (knowledge.Retriever, error) {
				hybrid, err := hybridRetriever(ctx, lab, "rust")
				if err != nil {
					return nil, err
				}
				bm25, err := lab.BM25("rust")
				if err != nil {
					return nil, err
				}
				return knowledge.Route(knowledge.RouteConfig{
					Routes: map[string]knowledge.Retriever{"lexical": bm25, "hybrid": hybrid},
					Router: routerFunc(func(_ context.Context, q string) (string, error) {
						if len(strings.Fields(q)) <= 4 {
							return "lexical", nil
						}
						return "hybrid", nil
					}),
				})
			},
		},
		{
			Name:        "compress",
			Description: "Находит кандидатов, затем сжимает их текст.\nОставляет только предложения по теме вопроса.",
			build: withHybrid(func(_ context.Context, _ *lab.Lab, base knowledge.Retriever) (knowledge.Retriever, error) {
				return knowledge.Compress(knowledge.CompressConfig{Retriever: base, Compressor: compressor{}})
			}),
		},
		{
			Name:        "parentchild",
			Description: "Ищет по маленьким чанкам.\nВозвращает полный родительский раздел.",
			build: withDense(func(_ context.Context, lab *lab.Lab, base knowledge.Retriever) (knowledge.Retriever, error) {
				return knowledge.ParentChild(knowledge.ParentChildConfig{Retriever: base, Fetcher: lab.ParentFetcher()})
			}),
		},
		{
			Name:        "automerge",
			Description: "Ищет маленькие чанки.\nЕсли рядом несколько из одного раздела, склеивает их в родителя.",
			build: withHybrid(func(_ context.Context, lab *lab.Lab, base knowledge.Retriever) (knowledge.Retriever, error) {
				return knowledge.AutoMerge(knowledge.AutoMergeConfig{Retriever: base, Fetcher: lab.ParentFetcher(), MinChildren: 2})
			}),
		},
		{
			Name:        "iterative",
			Description: "Ищет первый набор чанков.\nЗадаёт уточняющий запрос и добавляет новые результаты.",
			build: withDense(func(_ context.Context, _ *lab.Lab, base knowledge.Retriever) (knowledge.Retriever, error) {
				return knowledge.Iterative(knowledge.IterativeConfig{
					Retriever: base,
					Planner:   &followupPlanner{mode: "iterative"},
					MaxHops:   1,
				})
			}),
		},
		{
			Name:        "flare",
			Description: "Ищет, пока в тексте не хватает слов вопроса.\nПри пробелах делает дополнительный запрос.",
			build: withDense(func(_ context.Context, _ *lab.Lab, base knowledge.Retriever) (knowledge.Retriever, error) {
				return knowledge.Iterative(knowledge.IterativeConfig{
					Retriever: base,
					Planner:   &followupPlanner{mode: "flare"},
					MaxHops:   1,
				})
			}),
		},
		{
			Name:        "corrective",
			Description: "Оценивает найденные чанки на релевантность.\nЕсли хороших мало, переписывает запрос и пробует снова.",
			build: withDense(func(_ context.Context, lab *lab.Lab, base knowledge.Retriever) (knowledge.Retriever, error) {
				bm25, err := lab.BM25("rust")
				if err != nil {
					return nil, err
				}
				return knowledge.Corrective(knowledge.CorrectiveConfig{
					Retriever: base,
					Grader:    graderFunc(cliGradeHits),
					Rewriter: rewriterFunc(func(_ context.Context, q string) (string, error) {
						return rewriteQuery(q) + " Rust Reference", nil
					}),
					Fallback: bm25,
				})
			}),
		},
		{
			Name:        "graph",
			Description: "Находит стартовые чанки и переходит по ссылкам между документами.\nДобавляет связанные чанки в выдачу.",
			build: withDense(func(_ context.Context, lab *lab.Lab, base knowledge.Retriever) (knowledge.Retriever, error) {
				return knowledge.Graph(knowledge.GraphConfig{
					Retriever: base,
					Expander:  &graphExpander{lab: lab},
				})
			}),
		},
		{
			Name:        "hopfield",
			Description: "Собирает ассоциативный вектор из найденных чанков.\nЕсли он далёк от вопроса, ищет дальше по разнице.",
			build: withDense(func(_ context.Context, lab *lab.Lab, base knowledge.Retriever) (knowledge.Retriever, error) {
				return knowledge.Hopfield(knowledge.HopfieldConfig{
					Retriever:         base,
					Embedder:          embedAdapter{emb: lab.Embedder()},
					ResidualQueryer:   &residualQueryer{emb: lab.Embedder()},
					MaxHops:           1,
					ResidualThreshold: 0.35,
				})
			}),
		},
		{
			Name:        "recursive",
			Description: "Сначала находит нужные документы.\nПотом уточняет поиск внутри их разделов.",
			build: withDense(func(_ context.Context, _ *lab.Lab, base knowledge.Retriever) (knowledge.Retriever, error) {
				return &recursiveRetriever{inner: base}, nil
			}),
		},
		{
			Name:        "sentencewindow",
			Description: "Ищет по отдельным предложениям.\nПоказывает окно соседних предложений вокруг найденного.",
			build: func(ctx context.Context, lab *lab.Lab) (knowledge.Retriever, error) {
				if err := requireCollection(ctx, lab, "w2b_sentence"); err != nil {
					return nil, err
				}
				base := lab.Dense("w2b_sentence")
				return knowledge.ParentChild(knowledge.ParentChildConfig{Retriever: base, Fetcher: lab.ParentFetcher()})
			},
		},
		{
			Name:        "raptor",
			Description: "Ищет по иерархии: от кратких выжимок к деталям.\nПомогает на общие вопросы.",
			build: func(ctx context.Context, lab *lab.Lab) (knowledge.Retriever, error) {
				if err := requireCollection(ctx, lab, "w2c_raptor"); err != nil {
					return nil, err
				}
				return lab.Dense("w2c_raptor"), nil
			},
		},
		{
			Name:        "latechunk",
			Description: "Эмбеддинги считаются по документу целиком.\nЧанки получают контекст соседних фрагментов.",
			build: func(ctx context.Context, lab *lab.Lab) (knowledge.Retriever, error) {
				if err := requireCollection(ctx, lab, "w2b_late"); err != nil {
					return nil, err
				}
				return lab.Dense("w2b_late"), nil
			},
		},
	}
}

func requireCollection(ctx context.Context, lab *lab.Lab, collection string) error {
	n, err := lab.Store().ChunkCount(ctx, collection)
	if err != nil {
		return err
	}
	if n == 0 {
		return fmt.Errorf("collection %q is empty; run `go test ./...` in examples/rag first", collection)
	}
	return nil
}

func hybridRetriever(ctx context.Context, lab *lab.Lab, collection string) (knowledge.Retriever, error) {
	bm25, err := lab.BM25(collection)
	if err != nil {
		return nil, err
	}
	dense := lab.Dense(collection)
	return knowledge.Hybrid(60, dense, bm25)
}

func cleanQuestion(q string) string {
	clean := strings.TrimSpace(q)
	prefixes := []string{
		"what is ", "what are ", "what does ", "how does ", "how do ", "how is ",
		"why does ", "why is ", "explain ", "tell me about ", "describe ",
	}
	lower := strings.ToLower(clean)
	for _, p := range prefixes {
		if strings.HasPrefix(lower, p) {
			clean = strings.TrimSpace(clean[len(p):])
			break
		}
	}
	return strings.TrimSpace(clean)
}

func rewriteQuery(q string) string {
	clean := cleanQuestion(q)
	if clean == "" {
		clean = strings.TrimSpace(q)
	}
	return clean + " Rust Reference"
}

func multiQueries(q string) []string {
	clean := cleanQuestion(q)
	if clean == "" {
		clean = strings.TrimSpace(q)
	}
	return []string{
		clean,
		clean + " example",
		clean + " rules",
	}
}

func stepBackQuery(q string) string {
	clean := cleanQuestion(q)
	return "Rust Reference overview and rules: " + clean
}

func hypotheticalDoc(q string) string {
	clean := cleanQuestion(q)
	return "In the Rust Reference, " + clean + ". This section explains the syntax, semantics, rules and examples of " + clean + " in the Rust programming language."
}

func subQueries(q string) []string {
	clean := cleanQuestion(q)
	parts := strings.FieldsFunc(clean, func(r rune) bool {
		return r == ',' || r == ';'
	})
	if len(parts) > 1 {
		out := make([]string, 0, len(parts))
		for _, p := range parts {
			for _, sub := range strings.Split(p, " and ") {
				sub = strings.TrimSpace(sub)
				if sub != "" {
					out = append(out, sub)
				}
			}
		}
		if len(out) > 0 {
			return out
		}
	}
	if idx := strings.Index(clean, " and "); idx > 0 {
		a := strings.TrimSpace(clean[:idx])
		b := strings.TrimSpace(clean[idx+5:])
		if a != "" && b != "" {
			return []string{a, b}
		}
	}
	return []string{clean}
}

func parseFilterDirectives(q string) (string, map[string]string) {
	fields := strings.Fields(q)
	filter := map[string]string{}
	var rest []string
	for _, f := range fields {
		if key, val, ok := strings.Cut(f, ":"); ok && (key == "path" || key == "title") && val != "" {
			filter[key] = val
			continue
		}
		rest = append(rest, f)
	}
	text := strings.TrimSpace(strings.Join(rest, " "))
	if text == "" {
		text = strings.TrimSpace(q)
	}
	if len(filter) == 0 {
		return text, nil
	}
	return text, filter
}

func planQuery(q string) knowledge.QueryPlan {
	text, filter := parseFilterDirectives(q)
	return knowledge.QueryPlan{Text: text, Filter: filter}
}

func looksLikeIdentifier(q string) bool {
	return strings.Contains(q, "_") || strings.Contains(q, "::") || strings.Contains(q, "`")
}

func queryTerms(q string) []string {
	seen := map[string]bool{}
	var out []string
	for _, tok := range lab.TokenizeWords(q) {
		if len([]rune(tok)) < 2 || stopWord(tok) || seen[tok] {
			continue
		}
		seen[tok] = true
		out = append(out, tok)
	}
	return out
}

func stopWord(w string) bool {
	switch w {
	case "the", "and", "for", "with", "that", "this", "from", "what", "how", "does", "are", "is", "of", "to", "in", "on", "a", "an", "it", "be", "can", "do", "rust", "reference":
		return true
	}
	return false
}

func overlap(hit knowledge.Hit, terms []string) int {
	hay := strings.ToLower(hit.Text + " " + hit.Metadata["title"] + " " + hit.Metadata["section"] + " " + hit.Metadata["path"])
	n := 0
	for _, term := range terms {
		if strings.Contains(hay, term) {
			n++
		}
	}
	return n
}

type rewriterFunc func(context.Context, string) (string, error)

func (f rewriterFunc) Rewrite(ctx context.Context, q string) (string, error) { return f(ctx, q) }

type expanderFunc func(context.Context, string) ([]string, error)

func (f expanderFunc) Expand(ctx context.Context, q string) ([]string, error) { return f(ctx, q) }

type generatorFunc func(context.Context, string) (string, error)

func (f generatorFunc) Hypothesize(ctx context.Context, q string) (string, error) {
	return f(ctx, q)
}

type decomposerFunc func(context.Context, string) ([]string, error)

func (f decomposerFunc) Decompose(ctx context.Context, q string) ([]string, error) {
	return f(ctx, q)
}

type plannerFunc func(context.Context, string) (knowledge.QueryPlan, error)

func (f plannerFunc) Plan(ctx context.Context, q string) (knowledge.QueryPlan, error) {
	return f(ctx, q)
}

type routerFunc func(context.Context, string) (string, error)

func (f routerFunc) Route(ctx context.Context, q string) (string, error) { return f(ctx, q) }

type graderFunc func(context.Context, string, []knowledge.Hit) ([]string, error)

func (f graderFunc) Grade(ctx context.Context, q string, hits []knowledge.Hit) ([]string, error) {
	return f(ctx, q, hits)
}

func cliGradeHits(_ context.Context, q string, hits []knowledge.Hit) ([]string, error) {
	terms := queryTerms(q)
	var accepted []string
	for _, h := range hits {
		if overlap(h, terms) > 0 || h.Score >= 0.80 {
			accepted = append(accepted, h.ChunkID)
		}
	}
	return accepted, nil
}

type followupPlanner struct {
	mode string
	mu   sync.Mutex
	used map[string]bool
}

func (p *followupPlanner) NextQuery(_ context.Context, query string, hits []knowledge.Hit) (string, bool, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.used == nil {
		p.used = make(map[string]bool)
	}
	if p.used[query] {
		return "", false, nil
	}
	if p.mode == "flare" {
		terms := queryTerms(query)
		if len(terms) > 0 && len(hits) > 0 {
			best := 0
			for _, h := range hits {
				if n := overlap(h, terms); n > best {
					best = n
				}
			}
			if best*2 >= len(terms) {
				p.used[query] = true
				return "", false, nil
			}
		}
	}
	p.used[query] = true
	clean := cleanQuestion(query)
	if p.mode == "flare" {
		return clean + " Rust Reference rules examples", true, nil
	}
	return clean + " example", true, nil
}

type compressor struct{}

func (compressor) Compress(ctx context.Context, query string, hits []knowledge.Hit) ([]knowledge.Hit, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	terms := queryTerms(query)
	out := make([]knowledge.Hit, 0, len(hits))
	for _, h := range hits {
		sentences := lab.SplitSentences(h.Text)
		type scored struct {
			text  string
			score int
		}
		var ranked []scored
		for _, s := range sentences {
			s = strings.TrimSpace(s)
			if s == "" {
				continue
			}
			score := 0
			lower := strings.ToLower(s)
			for _, term := range terms {
				if strings.Contains(lower, term) {
					score++
				}
			}
			ranked = append(ranked, scored{text: s, score: score})
		}
		if len(ranked) == 0 {
			continue
		}
		sort.SliceStable(ranked, func(i, j int) bool { return ranked[i].score > ranked[j].score })
		var kept []string
		used := 0
		for _, item := range ranked {
			if len(kept) >= 3 {
				break
			}
			if used+len(item.text) > 700 && len(kept) > 0 {
				continue
			}
			kept = append(kept, item.text)
			used += len(item.text)
		}
		if len(kept) == 0 {
			continue
		}
		out = append(out, knowledge.Hit{
			ChunkID:  h.ChunkID,
			Text:     strings.Join(kept, " "),
			Score:    h.Score,
			Metadata: h.Metadata,
		})
	}
	return out, nil
}

type featureReranker struct{}

func (featureReranker) Rerank(_ context.Context, query string, hits []knowledge.Hit) ([]knowledge.Hit, error) {
	terms := queryTerms(query)
	scored := make([]knowledge.Hit, len(hits))
	copy(scored, hits)
	sort.SliceStable(scored, func(i, j int) bool {
		si := float64(overlap(scored[i], terms))*1.5 + scored[i].Score
		sj := float64(overlap(scored[j], terms))*1.5 + scored[j].Score
		if si != sj {
			return si > sj
		}
		return scored[i].ChunkID < scored[j].ChunkID
	})
	return scored, nil
}

type maxSimReranker struct {
	emb   *lab.E5Embedder
	mu    sync.Mutex
	cache map[string][][]float32
}

func (r *maxSimReranker) Rerank(ctx context.Context, query string, hits []knowledge.Hit) ([]knowledge.Hit, error) {
	qvecs, err := r.emb.EmbedTokens(ctx, "query: "+query)
	if err != nil {
		return nil, err
	}
	scores := make(map[string]float64, len(hits))
	for _, h := range hits {
		key := h.ChunkID
		r.mu.Lock()
		if r.cache == nil {
			r.cache = make(map[string][][]float32)
		}
		vecs, ok := r.cache[key]
		r.mu.Unlock()
		if !ok {
			vecs, err = r.emb.EmbedTokens(ctx, "passage: "+h.Text)
			if err != nil {
				return nil, err
			}
			r.mu.Lock()
			r.cache[key] = vecs
			r.mu.Unlock()
		}
		if len(qvecs) == 0 || len(vecs) == 0 {
			scores[key] = 0
			continue
		}
		total := 0.0
		for _, qv := range qvecs {
			best := math.Inf(-1)
			for _, pv := range vecs {
				s := 0.0
				for d := range qv {
					s += float64(qv[d]) * float64(pv[d])
				}
				if s > best {
					best = s
				}
			}
			total += best
		}
		scores[key] = total / float64(len(qvecs))
	}
	out := make([]knowledge.Hit, len(hits))
	copy(out, hits)
	sort.SliceStable(out, func(i, j int) bool {
		if scores[out[i].ChunkID] != scores[out[j].ChunkID] {
			return scores[out[i].ChunkID] > scores[out[j].ChunkID]
		}
		return out[i].ChunkID < out[j].ChunkID
	})
	return out, nil
}

type rerankRetriever struct {
	inner      knowledge.Retriever
	reranker   knowledge.Reranker
	candidates int
}

func (r *rerankRetriever) Retrieve(ctx context.Context, q knowledge.Query) ([]knowledge.Hit, error) {
	if ctx == nil {
		return nil, fmt.Errorf("%w: context is required", knowledge.ErrInvalidQuery)
	}
	want := q.TopK
	if want <= 0 {
		want = 5
	}
	innerQ := q
	if r.candidates > 0 {
		innerQ.TopK = r.candidates
	} else {
		innerQ.TopK = want * 2
		if innerQ.TopK < 8 {
			innerQ.TopK = 8
		}
		if innerQ.TopK > 20 {
			innerQ.TopK = 20
		}
	}
	hits, err := r.inner.Retrieve(ctx, innerQ)
	if err != nil {
		return nil, err
	}
	if len(hits) == 0 {
		return nil, nil
	}
	ranked, err := r.reranker.Rerank(ctx, q.Text, hits)
	if err != nil {
		return nil, err
	}
	byID := make(map[string]knowledge.Hit, len(hits))
	for _, h := range hits {
		byID[h.ChunkID] = h
	}
	seen := make(map[string]bool, len(ranked))
	out := make([]knowledge.Hit, 0, want)
	for _, rh := range ranked {
		if seen[rh.ChunkID] {
			return nil, fmt.Errorf("%w: reranker returned duplicate id", knowledge.ErrRerank)
		}
		orig, ok := byID[rh.ChunkID]
		if !ok {
			return nil, fmt.Errorf("%w: reranker returned unknown id", knowledge.ErrRerank)
		}
		seen[rh.ChunkID] = true
		out = append(out, orig)
		if len(out) >= want {
			break
		}
	}
	return out, nil
}

type metadataRetriever struct {
	inner knowledge.Retriever
}

func (r *metadataRetriever) Retrieve(ctx context.Context, q knowledge.Query) ([]knowledge.Hit, error) {
	text, filter := parseFilterDirectives(q.Text)
	rq := q
	rq.Text = text
	if filter != nil {
		rq.Filter = filter
	}
	return r.inner.Retrieve(ctx, rq)
}

type recursiveRetriever struct {
	inner knowledge.Retriever
}

func (r *recursiveRetriever) Retrieve(ctx context.Context, q knowledge.Query) ([]knowledge.Hit, error) {
	if ctx == nil {
		return nil, fmt.Errorf("%w: context is required", knowledge.ErrInvalidQuery)
	}
	limit := q.TopK
	if limit <= 0 {
		limit = 5
	}
	rootQ := q
	rootQ.TopK = 3
	roots, err := r.inner.Retrieve(ctx, rootQ)
	if err != nil {
		return nil, err
	}
	if len(roots) == 0 {
		return nil, nil
	}
	var paths []string
	seenPath := map[string]bool{}
	for _, h := range roots {
		p := h.Metadata["path"]
		if p == "" {
			p = h.Source.ID
		}
		if p != "" && !seenPath[p] && len(paths) < 2 {
			seenPath[p] = true
			paths = append(paths, p)
		}
	}
	seenHit := map[string]bool{}
	var out []knowledge.Hit
	for _, h := range roots {
		if !seenHit[h.ChunkID] {
			seenHit[h.ChunkID] = true
			out = append(out, h)
		}
	}
	for _, p := range paths {
		drill := q
		drill.TopK = 3
		filter := make(map[string]string, len(q.Filter)+1)
		for k, v := range q.Filter {
			filter[k] = v
		}
		filter["path"] = p
		drill.Filter = filter
		hits, err := r.inner.Retrieve(ctx, drill)
		if err != nil {
			return nil, err
		}
		for _, h := range hits {
			if !seenHit[h.ChunkID] {
				seenHit[h.ChunkID] = true
				out = append(out, h)
			}
		}
	}
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

type graphExpander struct {
	lab *lab.Lab
}

func (e *graphExpander) Expand(_ context.Context, query string, seeds []knowledge.Hit) ([]knowledge.Hit, error) {
	seedPaths := make(map[string]bool)
	var linked []string
	seenLink := map[string]bool{}
	for _, h := range seeds {
		p := h.Metadata["path"]
		if p == "" {
			p = h.Source.ID
		}
		if p != "" {
			seedPaths[p] = true
		}
		doc, ok := e.lab.Doc(p)
		if !ok {
			continue
		}
		for _, target := range doc.Links {
			if !seedPaths[target] && !seenLink[target] {
				seenLink[target] = true
				linked = append(linked, target)
			}
		}
	}
	if len(linked) == 0 {
		return nil, nil
	}
	terms := queryTerms(query)
	type scored struct {
		chunk lab.Chunk
		score float64
	}
	var ranked []scored
	for _, c := range e.lab.Chunks() {
		p := c.Metadata["path"]
		if !seenLink[p] {
			continue
		}
		hit := chunkToHit(c, lab.Tenant)
		score := float64(overlap(hit, terms)) * 2
		if p == linked[0] {
			score += 0.5
		}
		ranked = append(ranked, scored{chunk: c, score: score})
	}
	sort.SliceStable(ranked, func(i, j int) bool {
		if ranked[i].score != ranked[j].score {
			return ranked[i].score > ranked[j].score
		}
		return ranked[i].chunk.ID < ranked[j].chunk.ID
	})
	if len(ranked) > 5 {
		ranked = ranked[:5]
	}
	out := make([]knowledge.Hit, 0, len(ranked))
	for _, item := range ranked {
		h := chunkToHit(item.chunk, lab.Tenant)
		h.Score = item.score
		out = append(out, h)
	}
	return out, nil
}

type embedAdapter struct {
	emb *lab.E5Embedder
}

func (a embedAdapter) Embed(ctx context.Context, text string) ([]float32, error) {
	return a.emb.Embed(ctx, text)
}

type residualQueryer struct {
	emb     *lab.E5Embedder
	mu      sync.Mutex
	anchors map[string][]float32
}

var anchorPhrases = []string{
	"lifetimes and borrowing rules",
	"trait objects and dynamic dispatch",
	"operator expressions and precedence",
	"pattern matching and match expressions",
	"closures and capture modes",
	"async await and futures",
	"macros and metavariables",
	"unsafe code and undefined behavior",
	"type layout and representation",
	"attributes and conditional compilation",
	"generics and trait bounds",
	"error handling and Result type",
	"modules and visibility",
	"destructors and drop order",
	"closure types and function pointers",
	"arrays slices and tuples",
}

func (q *residualQueryer) QueryFromResidual(ctx context.Context, query string, residual []float32) (string, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.anchors == nil {
		q.anchors = make(map[string][]float32, len(anchorPhrases))
	}
	bestPhrase := ""
	bestScore := math.Inf(-1)
	for _, phrase := range anchorPhrases {
		vec, ok := q.anchors[phrase]
		if !ok {
			var err error
			vec, err = q.emb.Embed(ctx, phrase)
			if err != nil {
				return "", err
			}
			q.anchors[phrase] = vec
		}
		if len(vec) != len(residual) {
			continue
		}
		score := 0.0
		for i := range residual {
			score += float64(residual[i]) * float64(vec[i])
		}
		if score > bestScore {
			bestScore = score
			bestPhrase = phrase
		}
	}
	if bestPhrase == "" {
		return query + " Rust Reference example", nil
	}
	return query + " " + bestPhrase, nil
}

func chunkToHit(c lab.Chunk, tenant string) knowledge.Hit {
	sourceID := c.Path
	if sourceID == "" {
		sourceID = c.DocumentID
	}
	meta := make(map[string]string, len(c.Metadata))
	for k, v := range c.Metadata {
		meta[k] = v
	}
	sens := c.Sensitivity
	if sens < knowledge.Public || sens > knowledge.Secret {
		sens = knowledge.Public
	}
	return knowledge.Hit{
		ChunkID:     c.ID,
		DocumentID:  c.DocumentID,
		Version:     "rust-reference-v1",
		TenantID:    tenant,
		Text:        c.Text,
		Source:      gobellim.SourceRef{Kind: "rust-reference", ID: sourceID},
		Sensitivity: sens,
		Metadata:    meta,
		ParentID:    c.ParentID,
	}
}

func Run(ctx context.Context, l *lab.Lab, recipe Recipe, question string, topK int) ([]Chunk, error) {
	retriever, err := recipe.build(ctx, l)
	if err != nil {
		return nil, err
	}
	q := knowledge.Query{
		Text:       question,
		Collection: "rust",
		TopK:       topK,
		Principal:  lab.DefaultPrincipal(),
	}
	hits, err := retriever.Retrieve(ctx, q)
	if err != nil {
		return nil, err
	}
	out := make([]Chunk, 0, topK)
	secretIDs := map[string]bool{}
	for _, h := range hits {
		if h.Sensitivity == knowledge.Secret {
			secretIDs[h.ChunkID] = true
		}
	}
	for _, h := range hits {
		if h.Sensitivity == knowledge.Secret || secretIDs[h.ChunkID] {
			continue
		}
		out = append(out, Chunk{Rank: len(out) + 1, Score: h.Score, Text: h.Text})
		if len(out) >= topK {
			break
		}
	}
	return out, nil
}

func Find(name string) (Recipe, bool) {
	for _, r := range List() {
		if r.Name == name {
			return r, true
		}
	}
	return Recipe{}, false
}
