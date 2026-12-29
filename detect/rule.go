package detect

import (
	"cmp"
	"context"
	"fmt"
	"regexp"
	"slices"
	"strings"

	gobellim "github.com/KirillYuzh/Gobellim"
)

// DataType selects a rule catalog group. The numeric values match the
// guardrails-llm-filter catalog the built-in rules come from.
type DataType int

const (
	Credentials  DataType = 1
	APIKeys      DataType = 2
	AccessTokens DataType = 3
	IPAddresses  DataType = 4
	PersonalData DataType = 5
	Custom       DataType = 6
)

// String returns the catalog name of d.
func (d DataType) String() string {
	switch d {
	case Credentials:
		return "credentials"
	case APIKeys:
		return "api_keys"
	case AccessTokens:
		return "access_tokens"
	case IPAddresses:
		return "ip_addresses"
	case PersonalData:
		return "personal_data"
	case Custom:
		return "custom"
	default:
		return "unknown"
	}
}

func dataTypeKnown(d DataType) bool {
	switch d {
	case Credentials, APIKeys, AccessTokens, IPAddresses, PersonalData, Custom:
		return true
	default:
		return false
	}
}

// Validator is a post-match check that turns a regex hit into a higher
// confidence value. A regex alone is not a DLP: checksums are what keep
// invoices and timestamps out of the masking.
type Validator string

const (
	ValidatorLuhn              Validator = "luhn"
	ValidatorSNILS             Validator = "snils"
	ValidatorINNPerson         Validator = "inn_person"
	ValidatorINNOrg            Validator = "inn_org"
	ValidatorOGRN              Validator = "ogrn"
	ValidatorOGRNIP            Validator = "ogrnip"
	ValidatorIBANMod97         Validator = "iban_mod97"
	ValidatorEmailASCII        Validator = "email_ascii"
	ValidatorPaymentCard       Validator = "payment_card"
	ValidatorPaymentCardNoLuhn Validator = "payment_card_no_luhn"
	ValidatorEntropy           Validator = "entropy"
	ValidatorBanlist           Validator = "banlist"
	ValidatorIPv4              Validator = "ip_v4"
	ValidatorIPv6              Validator = "ip_v6"
	ValidatorIPPublic          Validator = "ip_public"
	ValidatorIPPrivate         Validator = "ip_private"
)

// Masking describes which part of a match becomes a placeholder and what
// placeholder type name is used.
type Masking struct {
	// CaptureGroups are 1-based regex group indexes; empty means the full match.
	// The first configured group that matched selects the value.
	CaptureGroups []int
	// Placeholder is the <TYPE_N> type name. It must match [A-Za-z0-9_]+.
	Placeholder string
}

// Rule is one deterministic detection rule.
type Rule struct {
	ID         string
	Name       string
	Group      string
	DataType   DataType
	Regex      string
	Keywords   []string
	Validators []Validator
	MinLength  int
	Entropy    float64
	Banlist    []string
	Masking    Masking
}

type compiledRule struct {
	rule    Rule
	re      *regexp.Regexp
	banlist map[string]struct{}
}

// Ruleset is an immutable compiled set of rules. It is safe for concurrent use.
type Ruleset struct {
	rules []compiledRule
}

type rulesetConfig struct {
	filter    bool
	dataTypes map[DataType]struct{}
}

// RulesetOption adjusts how NewBuiltinRuleset selects built-in rules.
type RulesetOption func(*rulesetConfig) error

// WithDataTypes limits a built-in ruleset to the given catalog groups. Unknown
// data types are a configuration error. Repeated options accumulate.
func WithDataTypes(dataTypes ...DataType) RulesetOption {
	copied := append([]DataType(nil), dataTypes...)
	return func(c *rulesetConfig) error {
		if c.dataTypes == nil {
			c.dataTypes = make(map[DataType]struct{}, len(copied))
		}
		for _, dt := range copied {
			if !dataTypeKnown(dt) {
				return fmt.Errorf("%w: unknown data type %d", gobellim.ErrInvalidConfig, dt)
			}
			c.dataTypes[dt] = struct{}{}
		}
		c.filter = true
		return nil
	}
}

// BuiltinRules returns a fresh copy of the built-in catalog: 46 manual rules
// and 220 rules generated from gitleaks. See NOTICE for attribution.
func BuiltinRules() []Rule {
	out := make([]Rule, len(builtinRules))
	for i, r := range builtinRules {
		out[i] = cloneRule(r)
	}
	return out
}

// NewBuiltinRuleset compiles the built-in catalog, optionally limited with
// WithDataTypes.
func NewBuiltinRuleset(opts ...RulesetOption) (*Ruleset, error) {
	cfg := rulesetConfig{}
	for _, opt := range opts {
		if opt == nil {
			continue
		}
		if err := opt(&cfg); err != nil {
			return nil, err
		}
	}
	if cfg.filter && len(cfg.dataTypes) == 0 {
		return nil, fmt.Errorf("%w: no data types selected", gobellim.ErrInvalidConfig)
	}
	rules := make([]Rule, 0, len(builtinRules))
	for _, r := range builtinRules {
		if cfg.filter {
			if _, ok := cfg.dataTypes[r.DataType]; !ok {
				continue
			}
		}
		rules = append(rules, r)
	}
	return newRuleset(rules...)
}

// NewRuleset validates and compiles rules. Duplicate IDs, unknown validators,
// invalid regular expressions, invalid placeholders and out-of-range capture
// groups are configuration errors.
func NewRuleset(rules ...Rule) (*Ruleset, error) {
	return newRuleset(rules...)
}

func newRuleset(rules ...Rule) (*Ruleset, error) {
	rs := &Ruleset{rules: make([]compiledRule, 0, len(rules))}
	seen := make(map[string]struct{}, len(rules))
	for _, input := range rules {
		r := cloneRule(input)
		if strings.TrimSpace(r.ID) == "" {
			return nil, fmt.Errorf("%w: rule %q has empty rule_id", gobellim.ErrInvalidConfig, r.Name)
		}
		if _, dup := seen[r.ID]; dup {
			return nil, fmt.Errorf("%w: duplicate rule_id %q", gobellim.ErrInvalidConfig, r.ID)
		}
		seen[r.ID] = struct{}{}
		if r.Regex == "" {
			return nil, fmt.Errorf("%w: rule %q has empty regex", gobellim.ErrInvalidConfig, r.ID)
		}
		for _, v := range r.Validators {
			if !validatorKnown(v) {
				return nil, fmt.Errorf("%w: rule %q has unknown validator %q", gobellim.ErrInvalidConfig, r.ID, v)
			}
		}
		if r.MinLength < 0 {
			return nil, fmt.Errorf("%w: rule %q has negative min_length %d", gobellim.ErrInvalidConfig, r.ID, r.MinLength)
		}
		if r.Entropy < 0 {
			return nil, fmt.Errorf("%w: rule %q has negative entropy %v", gobellim.ErrInvalidConfig, r.ID, r.Entropy)
		}
		if !isWordString(r.Masking.Placeholder) || len(r.Masking.Placeholder) > maxPlaceholderLen {
			return nil, fmt.Errorf("%w: rule %q has invalid placeholder %q", gobellim.ErrInvalidConfig, r.ID, r.Masking.Placeholder)
		}
		re, err := regexp.Compile("(?m)" + r.Regex)
		if err != nil {
			return nil, fmt.Errorf("%w: rule %q regex: %w", gobellim.ErrInvalidConfig, r.ID, err)
		}
		for _, group := range r.Masking.CaptureGroups {
			if group < 1 || group > re.NumSubexp() {
				return nil, fmt.Errorf("%w: rule %q capture group %d is out of range (regex has %d groups)", gobellim.ErrInvalidConfig, r.ID, group, re.NumSubexp())
			}
		}
		var banlist map[string]struct{}
		if len(r.Banlist) > 0 {
			banlist = make(map[string]struct{}, len(r.Banlist))
			for _, entry := range r.Banlist {
				banlist[strings.ToLower(entry)] = struct{}{}
			}
		}
		rs.rules = append(rs.rules, compiledRule{rule: r, re: re, banlist: banlist})
	}
	return rs, nil
}

func cloneRule(r Rule) Rule {
	r.Keywords = append([]string(nil), r.Keywords...)
	r.Validators = append([]Validator(nil), r.Validators...)
	r.Banlist = append([]string(nil), r.Banlist...)
	r.Masking.CaptureGroups = append([]int(nil), r.Masking.CaptureGroups...)
	return r
}

type scanMatch struct {
	start       int
	end         int
	ruleID      string
	dataType    DataType
	placeholder string
}

func (cr *compiledRule) accepts(candidate string) bool {
	digits := digitsOnly(candidate)
	for _, v := range cr.rule.Validators {
		switch v {
		case ValidatorLuhn:
			if !luhnValid(digits) {
				return false
			}
		case ValidatorSNILS:
			if !snilsValid(digits) {
				return false
			}
		case ValidatorINNPerson:
			if !innPersonValid(digits) {
				return false
			}
		case ValidatorINNOrg:
			if !innOrgValid(digits) {
				return false
			}
		case ValidatorOGRN:
			if !ogrnValid(digits) {
				return false
			}
		case ValidatorOGRNIP:
			if !ogrnipValid(digits) {
				return false
			}
		case ValidatorIBANMod97:
			if !ibanValid(candidate) {
				return false
			}
		case ValidatorEmailASCII:
			if !emailASCIIValid(candidate) {
				return false
			}
		case ValidatorPaymentCard:
			if !paymentCardValid(digits) {
				return false
			}
		case ValidatorPaymentCardNoLuhn:
			if !paymentCardShape(digits) {
				return false
			}
		case ValidatorEntropy, ValidatorBanlist:
			// Applied through the rule fields below.
		case ValidatorIPv4:
			addr, ok := parseIPCandidate(candidate)
			if !ok || !addr.Is4() {
				return false
			}
		case ValidatorIPv6:
			addr, ok := parseIPCandidate(candidate)
			if !ok || !addr.Is6() {
				return false
			}
		case ValidatorIPPublic:
			addr, ok := parseIPCandidate(candidate)
			if !ok || isPrivateOrLocal(addr) {
				return false
			}
		case ValidatorIPPrivate:
			addr, ok := parseIPCandidate(candidate)
			if !ok || !isPrivateOrLocal(addr) {
				return false
			}
		default:
			return false
		}
	}
	if cr.rule.Entropy > 0 && shannonEntropy(candidate) < cr.rule.Entropy {
		return false
	}
	if len(cr.banlist) > 0 {
		if _, banned := cr.banlist[strings.ToLower(candidate)]; banned {
			return false
		}
	}
	return true
}

func (rs *Ruleset) scan(text string) []scanMatch {
	var all []scanMatch
	lowerText := strings.ToLower(text)
	for i := range rs.rules {
		cr := &rs.rules[i]
		if len(cr.rule.Keywords) > 0 && !hasKeyword(lowerText, cr.rule.Keywords) {
			continue
		}
		locs := cr.re.FindAllStringSubmatchIndex(text, -1)
		for _, loc := range locs {
			start, end, ok := semanticSpan(loc, text, cr.rule.Masking.CaptureGroups)
			if !ok {
				continue
			}
			candidate := text[start:end]
			if cr.rule.MinLength > 0 && len(candidate) < cr.rule.MinLength {
				continue
			}
			if !cr.accepts(candidate) {
				continue
			}
			all = append(all, scanMatch{
				start:       start,
				end:         end,
				ruleID:      cr.rule.ID,
				dataType:    cr.rule.DataType,
				placeholder: cr.rule.Masking.Placeholder,
			})
		}
	}
	return resolveConflicts(text, all)
}

func semanticSpan(loc []int, text string, captureGroups []int) (start, end int, ok bool) {
	if len(loc) < 2 || loc[0] < 0 || loc[1] < loc[0] || loc[1] > len(text) {
		return 0, 0, false
	}
	if len(captureGroups) == 0 {
		return loc[0], loc[1], loc[0] < loc[1]
	}
	for _, group := range captureGroups {
		idx := group * 2
		if idx+1 >= len(loc) {
			continue
		}
		gs, ge := loc[idx], loc[idx+1]
		if gs < 0 || ge <= gs || ge > len(text) {
			continue
		}
		return gs, ge, true
	}
	return 0, 0, false
}

// resolveConflicts coalesces overlapping matches into one union span so no
// detected byte is emitted unmasked. The span is attributed to its longest
// constituent (then lowest start, then rule ID for determinism).
func hasKeyword(lowerText string, keywords []string) bool {
	for _, kw := range keywords {
		if kw != "" && strings.Contains(lowerText, strings.ToLower(kw)) {
			return true
		}
	}
	return false
}

func resolveConflicts(text string, matches []scanMatch) []scanMatch {
	if len(matches) <= 1 {
		return matches
	}
	slices.SortFunc(matches, func(a, b scanMatch) int {
		if a.start != b.start {
			return cmp.Compare(a.start, b.start)
		}
		if left, right := a.end-a.start, b.end-b.start; left != right {
			return cmp.Compare(right, left)
		}
		return cmp.Compare(a.ruleID, b.ruleID)
	})
	resolved := make([]scanMatch, 0, len(matches))
	runStart, runEnd := matches[0].start, matches[0].end
	run := []scanMatch{matches[0]}
	for _, m := range matches[1:] {
		if m.start < runEnd {
			run = append(run, m)
			if m.end > runEnd {
				runEnd = m.end
			}
			continue
		}
		resolved = append(resolved, coalesce(text, runStart, runEnd, run))
		runStart, runEnd = m.start, m.end
		run = []scanMatch{m}
	}
	resolved = append(resolved, coalesce(text, runStart, runEnd, run))
	return resolved
}

func coalesce(text string, start, end int, run []scanMatch) scanMatch {
	if len(run) == 1 {
		return run[0]
	}
	primary := run[0]
	for _, m := range run[1:] {
		if preferAsPrimary(m, primary) {
			primary = m
		}
	}
	primary.start = start
	primary.end = end
	return primary
}

func preferAsPrimary(m, cur scanMatch) bool {
	if ml, cl := m.end-m.start, cur.end-cur.start; ml != cl {
		return ml > cl
	}
	if m.start != cur.start {
		return m.start < cur.start
	}
	return m.ruleID < cur.ruleID
}

// Masked is the result of masking one text. Originals live only in Mapping.
type Masked struct {
	Text      string
	RuleIDs   []string
	DataTypes []DataType
	Mapping   *Mapping
}

// Mask runs every compiled rule over text, validates candidates, coalesces
// overlaps and replaces each distinct original with a placeholder. Numbering
// skips placeholder literals already present in text so user text survives.
func (rs *Ruleset) Mask(ctx context.Context, text string) (Masked, error) {
	if rs == nil {
		return Masked{}, fmt.Errorf("%w: nil ruleset", gobellim.ErrInvalidConfig)
	}
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return Masked{}, err
		}
	}
	matches := rs.scan(text)
	if len(matches) == 0 {
		return Masked{Text: text}, nil
	}
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return Masked{}, err
		}
	}

	maxIndex := make(map[string]int)
	scanPlaceholderLiterals(text, func(_, typ string, index int) {
		if index > maxIndex[typ] {
			maxIndex[typ] = index
		}
	})

	byOriginal := make(map[string]string)
	mapping := &Mapping{values: make(map[string]string)}
	var (
		ruleIDs   []string
		ruleSeen  = make(map[string]struct{})
		dataTypes []DataType
		dtSeen    = make(map[DataType]struct{})
		builder   strings.Builder
	)
	builder.Grow(len(text))
	pos := 0
	for _, m := range matches {
		if _, ok := ruleSeen[m.ruleID]; !ok {
			ruleSeen[m.ruleID] = struct{}{}
			ruleIDs = append(ruleIDs, m.ruleID)
		}
		if _, ok := dtSeen[m.dataType]; !ok {
			dtSeen[m.dataType] = struct{}{}
			dataTypes = append(dataTypes, m.dataType)
		}
		original := text[m.start:m.end]
		placeholder, ok := byOriginal[original]
		if !ok {
			index := maxIndex[m.placeholder] + 1
			maxIndex[m.placeholder] = index
			placeholder = formatPlaceholder(m.placeholder, index)
			byOriginal[original] = placeholder
			mapping.values[placeholder] = original
		}
		builder.WriteString(text[pos:m.start])
		builder.WriteString(placeholder)
		pos = m.end
	}
	builder.WriteString(text[pos:])
	return Masked{
		Text:      builder.String(),
		RuleIDs:   ruleIDs,
		DataTypes: dataTypes,
		Mapping:   mapping,
	}, nil
}

// Detect implements Detector. A ruleset can only mask or report no finding.
func (rs *Ruleset) Detect(ctx context.Context, text string) (Finding, error) {
	masked, err := rs.Mask(ctx, text)
	if err != nil {
		return Finding{}, err
	}
	if len(masked.RuleIDs) == 0 {
		return Finding{Action: ActionNone, Masked: text}, nil
	}
	return Finding{
		Action:  ActionMask,
		RuleIDs: masked.RuleIDs,
		Masked:  masked.Text,
		Mapping: masked.Mapping,
	}, nil
}
