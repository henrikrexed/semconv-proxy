package collapse

import "sort"

// ClusterRecommendation is the advisory unit surfaced into the WS1/WS3
// recommendation view. It collapses the pairwise FD candidates into one
// actionable card per scope so the UI shows "keep one of {…}, drop the rest"
// instead of the C(n,2) pairwise expansion of a single equivalence cluster.
//
// Advisory only — the operator opts in; nothing here enforces a collapse.
type ClusterRecommendation struct {
	Scope Scope `json:"scope"`
	// Kind is "equivalent-cluster" (mutually 1:1 members; keep any one) or
	// "determined" (Drop is a function of Keep; keep the key).
	Kind string `json:"kind"`
	// Keep is the attribute to retain; Drop are the redundant attributes.
	Keep    string   `json:"keep"`
	Drop    []string `json:"drop"`
	Members []string `json:"members"`
	// Confidence is the weakest supporting pair's confidence (conservative).
	Confidence float64 `json:"confidence"`
	// Samples is the smallest co-present sample count among supporting pairs.
	Samples int `json:"samples"`
}

// unionFind is a tiny disjoint-set over attribute names (per scope).
type unionFind struct{ parent map[string]string }

func newUnionFind() *unionFind { return &unionFind{parent: map[string]string{}} }

func (u *unionFind) find(x string) string {
	if _, ok := u.parent[x]; !ok {
		u.parent[x] = x
	}
	for u.parent[x] != x {
		u.parent[x] = u.parent[u.parent[x]] // path halving
		x = u.parent[x]
	}
	return x
}

func (u *unionFind) union(a, b string) {
	ra, rb := u.find(a), u.find(b)
	if ra != rb {
		u.parent[ra] = rb
	}
}

// Clusters folds a Report's pairwise candidates into grouped recommendations.
// Equivalent (1:1) candidates within a scope are unioned transitively into one
// cluster (so {pod.name↔pod.uid, pod.uid↔pod.ip, …} becomes a single card).
// Determined candidates are emitted individually unless the redundant member is
// already covered by an equivalence cluster in the same scope.
func Clusters(rep Report) []ClusterRecommendation {
	// Group candidates by scope.
	type byScope struct {
		eq  []Candidate
		det []Candidate
	}
	scoped := map[Scope]*byScope{}
	card := map[string]int64{} // per (scope|attr) richest observed cardinality
	ck := func(s Scope, a string) string { return s.Signal + "\x00" + s.Scope + "\x00" + a }
	note := func(s Scope, a string, c int64) {
		if c > card[ck(s, a)] {
			card[ck(s, a)] = c
		}
	}
	for _, c := range rep.Candidates {
		bs := scoped[c.Scope]
		if bs == nil {
			bs = &byScope{}
			scoped[c.Scope] = bs
		}
		note(c.Scope, c.A, c.CardA)
		note(c.Scope, c.B, c.CardB)
		switch c.Relation {
		case RelationEquivalent:
			bs.eq = append(bs.eq, c)
		case RelationDetermined:
			bs.det = append(bs.det, c)
		}
	}

	var out []ClusterRecommendation
	for scope, bs := range scoped {
		covered := map[string]bool{} // attrs already in an equivalence cluster

		// --- equivalence clusters (transitive) ---
		uf := newUnionFind()
		for _, c := range bs.eq {
			uf.union(c.A, c.B)
		}
		// Aggregate per component: members, weakest confidence, min samples.
		type agg struct {
			members map[string]bool
			conf    float64
			samples int
			init    bool
		}
		comps := map[string]*agg{}
		for _, c := range bs.eq {
			root := uf.find(c.A)
			a := comps[root]
			if a == nil {
				a = &agg{members: map[string]bool{}, conf: 1, samples: 1 << 62}
				comps[root] = a
			}
			a.members[c.A] = true
			a.members[c.B] = true
			if c.Confidence < a.conf {
				a.conf = c.Confidence
			}
			if c.Samples < a.samples {
				a.samples = c.Samples
			}
		}
		for _, a := range comps {
			if len(a.members) < 2 {
				continue
			}
			members := keys(a.members)
			for _, m := range members {
				covered[m] = true
			}
			keep := pickKeep(scope, members, card, ck)
			out = append(out, ClusterRecommendation{
				Scope:      scope,
				Kind:       "equivalent-cluster",
				Keep:       keep,
				Drop:       without(members, keep),
				Members:    members,
				Confidence: a.conf,
				Samples:    a.samples,
			})
		}

		// --- determined (directional) recommendations ---
		seen := map[string]bool{}
		for _, c := range bs.det {
			if covered[c.Redundant] {
				continue // the redundant attr is already handled by a cluster
			}
			keep := c.A
			if c.Redundant == c.A {
				keep = c.B
			}
			key := keep + "=>" + c.Redundant
			if seen[key] {
				continue
			}
			seen[key] = true
			out = append(out, ClusterRecommendation{
				Scope:      scope,
				Kind:       "determined",
				Keep:       keep,
				Drop:       []string{c.Redundant},
				Members:    sortedPair(keep, c.Redundant),
				Confidence: c.Confidence,
				Samples:    c.Samples,
			})
		}
	}

	// Deterministic ordering: highest confidence first, then scope, then keep.
	sort.Slice(out, func(i, j int) bool {
		if out[i].Confidence != out[j].Confidence {
			return out[i].Confidence > out[j].Confidence
		}
		if out[i].Scope.Signal != out[j].Scope.Signal {
			return out[i].Scope.Signal < out[j].Scope.Signal
		}
		if out[i].Scope.Scope != out[j].Scope.Scope {
			return out[i].Scope.Scope < out[j].Scope.Scope
		}
		return out[i].Keep < out[j].Keep
	})
	return out
}

// pickKeep chooses the attribute to retain: the richest-cardinality member
// (most complete key), tie-broken lexically for determinism.
func pickKeep(scope Scope, members []string, card map[string]int64, ck func(Scope, string) string) string {
	keep := members[0]
	best := card[ck(scope, keep)]
	for _, m := range members[1:] {
		c := card[ck(scope, m)]
		if c > best || (c == best && m < keep) {
			keep, best = m, c
		}
	}
	return keep
}

func keys(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func without(xs []string, x string) []string {
	out := make([]string, 0, len(xs))
	for _, v := range xs {
		if v != x {
			out = append(out, v)
		}
	}
	return out
}

func sortedPair(a, b string) []string {
	if a > b {
		a, b = b, a
	}
	return []string{a, b}
}
