package run

import (
	"fmt"
	"strconv"
	"strings"

	millv1 "github.com/steading-ai/mill/gen/mill/v1"
)

// A gate's `auto` predicate, and the little language it is written in.
//
// docs/domain-model.md §Gate defines it as "a predicate over prior evidence
// and the run's tier, e.g. `verdict.decision == approve && tier <= feature`".
// That sentence is the whole specification, so the language here is exactly
// what it describes and nothing else: comparisons of a name against a
// literal, joined by `&&` and `||`, negated by `!`, grouped by parentheses.
// There are no arithmetic operators, no function calls, and no way to reach
// anything the run has not already established as evidence.
//
// Three rules make it safe to be wrong in:
//
//   - A bare word that names nothing in the environment is a string literal,
//     so `approve` and `feature` need no quotes.
//   - A dotted path that resolves to nothing is undefined, and undefined
//     compares equal to nothing at all. A gate whose evidence has not been
//     produced is therefore not auto-approved.
//   - `tier` compares by rank, not by spelling, so `tier <= feature` means
//     what it reads as.

// predicateEnv is what a predicate may see: the run's tier, the evidence
// prior steps closed on — under both the step's name and its evidence kind —
// and the verdicts `verdict(<step>)` names a step to reach.
//
// The reasons are a pointer so that a copy of the environment shares them: a
// predicate that could not be answered — a step that closed on no verdict,
// or none at all — is false, and a false predicate files a gate for a human.
// What that human should not have to do is guess why, so the environment
// collects the reason as it evaluates and the run prints it
// ([Runner.runGate]).
type predicateEnv struct {
	values   map[string]any
	verdicts map[string]map[string]any
	reasons  *[]string
}

// note records why a name resolved to nothing.
func (e predicateEnv) note(format string, args ...any) {
	if e.reasons != nil {
		*e.reasons = append(*e.reasons, fmt.Sprintf(format, args...))
	}
}

// why is every reason the environment collected, in order.
func (e predicateEnv) why() []string {
	if e.reasons == nil {
		return nil
	}
	return *e.reasons
}

// tierValue is a tier as an operand: comparable by rank against another
// tier's name.
type tierValue millv1.Tier

// undefined is a path that resolved to nothing. It equals nothing, including
// itself, so a predicate over evidence that does not exist is false rather
// than accidentally true.
type undefined struct{}

// newPredicateEnv builds the environment from the run and its ledger.
func newPredicateEnv(run *millv1.Run, detail *millv1.InspectResponse) predicateEnv {
	env := predicateEnv{
		values:   map[string]any{"tier": tierValue(run.GetTier())},
		verdicts: map[string]map[string]any{},
		reasons:  &[]string{},
	}
	for _, d := range detail.GetSteps() {
		value := evidenceValue(d.GetEvidence())
		if value == nil {
			continue
		}
		// Under the step's name, and under the kind of fact it is. The
		// ledger is in order, so a later attempt's evidence replaces an
		// earlier one's.
		env.values[d.GetStepRun().GetStepName()] = value
		env.values[evidenceName(d.GetEvidence().GetKind())] = value
		if d.GetEvidence().GetKind() == millv1.EvidenceKind_EVIDENCE_KIND_VERDICT {
			env.verdicts[d.GetStepRun().GetStepName()] = value
		}
	}
	return env
}

// evidenceValue is one piece of evidence as a predicate sees it: a map of
// fields, with `value` holding the scalar for the kinds that are one.
func evidenceValue(e *millv1.Evidence) map[string]any {
	switch e.GetKind() {
	case millv1.EvidenceKind_EVIDENCE_KIND_VERDICT:
		blocking := 0
		for _, finding := range e.GetVerdict().GetFindings() {
			if finding.GetSeverity() == millv1.FindingSeverity_FINDING_SEVERITY_BLOCKING {
				blocking++
			}
		}
		return map[string]any{
			"decision": decisionWord(e.GetVerdict().GetDecision()),
			"findings": float64(len(e.GetVerdict().GetFindings())),
			"blocking": float64(blocking),
		}
	case millv1.EvidenceKind_EVIDENCE_KIND_EXIT:
		return map[string]any{"status": float64(e.GetExit().GetStatus())}
	case millv1.EvidenceKind_EVIDENCE_KIND_STRUCTURED:
		return e.GetStructured().AsMap()
	case millv1.EvidenceKind_EVIDENCE_KIND_COMMIT:
		return map[string]any{"value": e.GetCommit()}
	case millv1.EvidenceKind_EVIDENCE_KIND_URL:
		return map[string]any{"value": e.GetUrl()}
	case millv1.EvidenceKind_EVIDENCE_KIND_STATUS:
		return map[string]any{"value": e.GetStatus()}
	case millv1.EvidenceKind_EVIDENCE_KIND_ARTIFACT:
		return map[string]any{"value": e.GetArtifact()}
	case millv1.EvidenceKind_EVIDENCE_KIND_GATE:
		return map[string]any{"value": e.GetGate()}
	default:
		return nil
	}
}

// truth is what a condition comes to: no, yes, or unknown when it rests on
// evidence that does not exist. The order is what makes `&&` the lesser of
// two, `||` the greater, and `!` the negative, so an unknown survives negation
// and only a condition that holds whatever the evidence says closes a gate.
type truth int

const (
	no      truth = -1
	unknown truth = 0
	yes     truth = 1
)

// truthOf is a settled condition.
func truthOf(b bool) truth {
	if b {
		return yes
	}
	return no
}

// evaluate reports whether a predicate holds in an environment. An empty
// predicate never holds: a gate with no policy is a gate for a human.
func evaluate(predicate string, env predicateEnv) (bool, error) {
	text := strings.TrimSpace(predicate)
	if text == "" {
		return false, nil
	}
	tokens, err := lex(text)
	if err != nil {
		return false, err
	}
	p := &parser{tokens: tokens, env: env}
	value, err := p.expression()
	if err != nil {
		return false, err
	}
	if p.next != len(p.tokens) {
		return false, fmt.Errorf("gate predicate %q: unexpected %q", predicate, p.tokens[p.next])
	}
	return value == yes, nil
}

// lex splits a predicate into words, operators and grouping. Quoted strings
// keep their quotes so the parser can tell one from a bare word.
func lex(text string) ([]string, error) {
	var tokens []string
	for i := 0; i < len(text); {
		c := text[i]
		switch {
		case c == ' ' || c == '\t' || c == '\n':
			i++
		case strings.HasPrefix(text[i:], "&&"), strings.HasPrefix(text[i:], "||"),
			strings.HasPrefix(text[i:], "=="), strings.HasPrefix(text[i:], "!="),
			strings.HasPrefix(text[i:], "<="), strings.HasPrefix(text[i:], ">="):
			tokens = append(tokens, text[i:i+2])
			i += 2
		case c == '(' || c == ')' || c == '!' || c == '<' || c == '>':
			tokens = append(tokens, text[i:i+1])
			i++
		case c == '\'' || c == '"':
			end := strings.IndexByte(text[i+1:], c)
			if end < 0 {
				return nil, fmt.Errorf("gate predicate: unterminated string in %q", text)
			}
			tokens = append(tokens, text[i:i+end+2])
			i += end + 2
		default:
			j := i
			for j < len(text) && isWordByte(text[j]) {
				j++
			}
			if j == i {
				return nil, fmt.Errorf("gate predicate: %q is not an operator", text[i:i+1])
			}
			tokens = append(tokens, text[i:j])
			i = j
		}
	}
	return tokens, nil
}

// isWordByte reports whether a byte may appear in a name or a number.
func isWordByte(c byte) bool {
	return c == '.' || c == '_' || c == '-' || c == ':' || c == '/' ||
		(c >= '0' && c <= '9') || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
}

// parser is a recursive descent over the token list.
type parser struct {
	tokens []string
	next   int
	env    predicateEnv
}

// peek is the next token, or empty at the end.
func (p *parser) peek() string {
	if p.next >= len(p.tokens) {
		return ""
	}
	return p.tokens[p.next]
}

// take consumes a token when it is the one expected.
func (p *parser) take(token string) bool {
	if p.peek() != token {
		return false
	}
	p.next++
	return true
}

// expression is a disjunction, the loosest binding.
func (p *parser) expression() (truth, error) {
	value, err := p.conjunction()
	if err != nil {
		return unknown, err
	}
	for p.take("||") {
		right, err := p.conjunction()
		if err != nil {
			return unknown, err
		}
		value = max(value, right)
	}
	return value, nil
}

// conjunction binds tighter than `||`.
func (p *parser) conjunction() (truth, error) {
	value, err := p.unary()
	if err != nil {
		return unknown, err
	}
	for p.take("&&") {
		right, err := p.unary()
		if err != nil {
			return unknown, err
		}
		value = min(value, right)
	}
	return value, nil
}

// unary is a negation or a primary.
func (p *parser) unary() (truth, error) {
	if p.take("!") {
		value, err := p.unary()
		return -value, err
	}
	return p.primary()
}

// primary is a parenthesised expression or a comparison.
func (p *parser) primary() (truth, error) {
	if p.take("(") {
		value, err := p.expression()
		if err != nil {
			return unknown, err
		}
		if !p.take(")") {
			return unknown, fmt.Errorf("gate predicate: expected ) at %q", p.peek())
		}
		return value, nil
	}
	return p.comparison()
}

// comparison is one operand, optionally compared against another. A bare
// operand is true only when it is the literal `true`.
func (p *parser) comparison() (truth, error) {
	left, err := p.operand()
	if err != nil {
		return unknown, err
	}
	switch op := p.peek(); op {
	case "==", "!=", "<", "<=", ">", ">=":
		p.next++
		right, err := p.operand()
		if err != nil {
			return unknown, err
		}
		return compare(left, op, right)
	default:
		holds, ok := left.(bool)
		if !ok {
			return unknown, fmt.Errorf("gate predicate: %v is not a condition", left)
		}
		return truthOf(holds), nil
	}
}

// operand resolves one name or literal.
func (p *parser) operand() (any, error) {
	token := p.peek()
	if token == "" {
		return nil, fmt.Errorf("gate predicate: an operand is missing")
	}
	if token == verdictOf && p.next+1 < len(p.tokens) && p.tokens[p.next+1] == "(" {
		return p.verdict()
	}
	p.next++
	switch {
	case token == "true":
		return true, nil
	case token == "false":
		return false, nil
	case len(token) > 1 && (token[0] == '\'' || token[0] == '"'):
		return token[1 : len(token)-1], nil
	}
	if number, err := strconv.ParseFloat(token, 64); err == nil {
		return number, nil
	}
	if !isName(token) {
		return nil, fmt.Errorf("gate predicate: %q is not a name", token)
	}
	return p.lookup(token), nil
}

// verdictOf is the one function the language has.
const verdictOf = "verdict"

// verdict resolves `verdict(<step>).<field>`: the named step's latest closed
// verdict, as the ledger holds it.
//
// The bare name `verdict` reaches the newest verdict of the run whatever
// step produced it, which is enough for a workflow with one reviewer and
// wrong for a workflow with two. `feature` has two — review-plan and review
// — and its plan gate is about the first of them, so the step has to be
// nameable. Nothing else in the language takes an argument, and nothing else
// needs to.
//
// A step that does not exist, or exists and closed on something other than a
// verdict, is undefined: the comparison is false, the gate is filed, and the
// reason is on the record rather than in a workflow author's head.
func (p *parser) verdict() (any, error) {
	p.next += 2 // the name and the (
	name := p.peek()
	if name == "" || name == ")" {
		return nil, fmt.Errorf("gate predicate: %s() needs the name of a step", verdictOf)
	}
	p.next++
	if len(name) > 1 && (name[0] == '\'' || name[0] == '"') {
		name = name[1 : len(name)-1]
	}
	if !p.take(")") {
		return nil, fmt.Errorf("gate predicate: expected ) after %s(%s at %q", verdictOf, name, p.peek())
	}
	fields, ok := p.env.verdicts[name]
	if !ok {
		p.env.note("no step named %s has closed on a verdict", name)
		p.skipField()
		return undefined{}, nil
	}
	field := p.field()
	if field == "" {
		return undefined{}, nil
	}
	value, ok := fields[field]
	if !ok {
		p.env.note("the verdict of %s has no %s", name, field)
		return undefined{}, nil
	}
	return value, nil
}

// field is the `.decision` a call is followed by, if it is followed by one.
func (p *parser) field() string {
	token := p.peek()
	if len(token) < 2 || token[0] != '.' {
		return ""
	}
	p.next++
	return token[1:]
}

// skipField consumes a field access whose call resolved to nothing, so that
// `verdict('nobody').decision` is one undefined operand rather than an
// operand and a stray token.
func (p *parser) skipField() { p.field() }

// isName reports whether a token could name something rather than being an
// operator.
func isName(token string) bool {
	for i := 0; i < len(token); i++ {
		if !isWordByte(token[i]) {
			return false
		}
	}
	return token != ""
}

// lookup resolves a name in the environment. A bare word that names nothing
// is a string literal; a dotted path that resolves to nothing is undefined.
func (p *parser) lookup(name string) any {
	head, rest, dotted := strings.Cut(name, ".")
	value, ok := p.env.values[head]
	if !ok {
		if dotted {
			return undefined{}
		}
		return name
	}
	if !dotted {
		if fields, isMap := value.(map[string]any); isMap {
			if scalar, has := fields["value"]; has {
				return scalar
			}
			return undefined{}
		}
		return value
	}
	fields, isMap := value.(map[string]any)
	if !isMap {
		return undefined{}
	}
	for _, part := range strings.Split(rest, ".") {
		field, has := fields[part]
		if !has {
			return undefined{}
		}
		if next, isMap := field.(map[string]any); isMap {
			fields = next
			continue
		}
		return field
	}
	return fields
}

// compare applies one operator to two operands. Tiers compare by rank,
// numbers numerically, strings by equality only, and a comparison with
// undefined is unknown.
func compare(left any, op string, right any) (truth, error) {
	if left == (undefined{}) || right == (undefined{}) {
		return unknown, nil
	}
	holds, err := compareDefined(left, op, right)
	return truthOf(holds), err
}

// compareDefined is [compare] over two operands that both exist.
func compareDefined(left any, op string, right any) (bool, error) {
	if tier, ok := left.(tierValue); ok {
		return compareTier(tier, op, right)
	}
	if tier, ok := right.(tierValue); ok {
		flipped, err := compareTier(tier, flip(op), left)
		return flipped, err
	}
	if a, ok := left.(float64); ok {
		b, ok := right.(float64)
		if !ok {
			return false, fmt.Errorf("gate predicate: %v is not a number", right)
		}
		return ordered(a, b, op)
	}
	if _, ok := right.(float64); ok {
		return false, fmt.Errorf("gate predicate: %v is not a number", left)
	}
	a, b := fmt.Sprint(left), fmt.Sprint(right)
	switch op {
	case "==":
		return a == b, nil
	case "!=":
		return a != b, nil
	default:
		return false, fmt.Errorf("gate predicate: %q does not order strings", op)
	}
}

// compareTier compares a tier against a tier's name by rank.
func compareTier(tier tierValue, op string, other any) (bool, error) {
	name := fmt.Sprint(other)
	rank, ok := tierRanks[name]
	if !ok {
		return false, fmt.Errorf("gate predicate: %q is not a tier", name)
	}
	return ordered(float64(tier), float64(rank), op)
}

// flip turns an operator around, for a comparison written the other way up.
func flip(op string) string {
	switch op {
	case "<":
		return ">"
	case "<=":
		return ">="
	case ">":
		return "<"
	case ">=":
		return "<="
	default:
		return op
	}
}

// ordered applies a comparison to two ranks.
func ordered(a, b float64, op string) (bool, error) {
	switch op {
	case "==":
		return a == b, nil
	case "!=":
		return a != b, nil
	case "<":
		return a < b, nil
	case "<=":
		return a <= b, nil
	case ">":
		return a > b, nil
	case ">=":
		return a >= b, nil
	default:
		return false, fmt.Errorf("gate predicate: %q is not an operator", op)
	}
}

// tierRanks is the tier vocabulary in the order docs/domain-model.md lists
// it, which is what makes `tier <= feature` mean what it reads as.
var tierRanks = map[string]millv1.Tier{
	"quick-fix": millv1.Tier_TIER_QUICK_FIX,
	"quick_fix": millv1.Tier_TIER_QUICK_FIX,
	"small":     millv1.Tier_TIER_SMALL,
	"feature":   millv1.Tier_TIER_FEATURE,
	"large":     millv1.Tier_TIER_LARGE,
}
