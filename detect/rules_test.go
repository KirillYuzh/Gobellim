package detect

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
)

func mustRuleset(t *testing.T, rules ...Rule) *Ruleset {
	t.Helper()
	rs, err := NewRuleset(rules...)
	if err != nil {
		t.Fatalf("NewRuleset: %v", err)
	}
	return rs
}

func emailRule() Rule {
	return Rule{
		ID:         "test.email",
		Name:       "test.email",
		Group:      "TEST",
		DataType:   PersonalData,
		Regex:      `([A-Za-z0-9._%+\-]+@[A-Za-z0-9.\-]+\.[A-Za-z]{2,})`,
		Validators: []Validator{ValidatorEmailASCII},
		Masking:    Masking{CaptureGroups: []int{1}, Placeholder: "EMAIL"},
	}
}

func TestBuiltinRulesCountAndCompile(t *testing.T) {
	rules := BuiltinRules()
	if len(rules) != 266 {
		t.Fatalf("len(BuiltinRules()) = %d, want 266", len(rules))
	}
	rs, err := NewBuiltinRuleset()
	if err != nil {
		t.Fatalf("NewBuiltinRuleset: %v", err)
	}
	if got := len(rs.rules); got != len(rules) {
		t.Fatalf("compiled rules = %d, want %d", got, len(rules))
	}
	var _ Detector = rs
	// Returned rules are copies: mutating them must not affect the catalog.
	rules[0].Masking.Placeholder = "MUTATED"
	if BuiltinRules()[0].Masking.Placeholder == "MUTATED" {
		t.Fatal("BuiltinRules returned shared mutable data")
	}
}

func TestBuiltinRulesetDataTypesOption(t *testing.T) {
	rs, err := NewBuiltinRuleset(WithDataTypes(IPAddresses))
	if err != nil {
		t.Fatalf("NewBuiltinRuleset: %v", err)
	}
	if len(rs.rules) == 0 {
		t.Fatal("no IP rules selected")
	}
	for _, r := range rs.rules {
		if r.rule.DataType != IPAddresses {
			t.Fatalf("rule %s has data type %d", r.rule.ID, r.rule.DataType)
		}
	}
	masked, err := rs.Mask(context.Background(), "alice@example.com")
	if err != nil {
		t.Fatal(err)
	}
	if masked.Text != "alice@example.com" || len(masked.RuleIDs) != 0 {
		t.Fatalf("email should not be masked without PersonalData: %+v", masked)
	}
	if _, err := NewBuiltinRuleset(WithDataTypes(DataType(99))); err == nil {
		t.Fatal("unknown data type accepted")
	}
	if _, err := NewBuiltinRuleset(WithDataTypes()); err == nil {
		t.Fatal("empty data type filter accepted")
	}
}

func TestBuiltinRuleExamples(t *testing.T) {
	rs, err := NewBuiltinRuleset()
	if err != nil {
		t.Fatalf("NewBuiltinRuleset: %v", err)
	}
	cases := []struct {
		name string
		text string
		want string
	}{
		{"email", "contact alice@example.com please", "<EMAIL_1>"},
		{"phone", "phone +7 912 345-67-89", "<PHONE_RU_1>"},
		{"card", "card 4111 1111 1111 1111", "<CREDIT_CARD_1>"},
		{"snils", "snils 112-233-445 95", "<SNILS_1>"},
		{"inn-person", "inn 500100732259", "<INN_PERSON_1>"},
		{"inn-org", "inn 7707083893", "<INN_ORG_1>"},
		{"ogrn", "ogrn 1027700132195", "<OGRN_1>"},
		{"ogrnip", "ogrnip 304500116000157", "<OGRNIP_1>"},
		{"iban", "iban GB82 WEST 1234 5698 7654 32", "<IBAN_1>"},
		{"url-creds", "url https://user:secret123@example.com/path", "<URL_WITH_CREDS_1>"},
		{"api-key", "key sk_live_" + "0123456789abcdefghijklmn", "<STRIPE_ACCESS_TOKEN_1>"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			masked, err := rs.Mask(context.Background(), tc.text)
			if err != nil {
				t.Fatalf("Mask: %v", err)
			}
			if !strings.Contains(masked.Text, tc.want) {
				t.Fatalf("Mask(%q) = %q, want %q; rules=%v", tc.text, masked.Text, tc.want, masked.RuleIDs)
			}
			if masked.Mapping == nil || masked.Mapping.Len() == 0 {
				t.Fatal("mapping is empty")
			}
			if got := masked.Mapping.Restore(masked.Text); got != tc.text {
				t.Fatalf("Restore(Mask(text)) = %q, want %q", got, tc.text)
			}
			if len(masked.RuleIDs) == 0 || len(masked.DataTypes) == 0 {
				t.Fatalf("missing rule attribution: %+v", masked)
			}
		})
	}
}

func TestRuleValidatorsAndRejections(t *testing.T) {
	vrule := func(id string, validators []Validator, entropy float64, banlist []string) Rule {
		return Rule{
			ID:         id,
			Name:       id,
			DataType:   Custom,
			Regex:      `V:(.*)`,
			Validators: validators,
			Entropy:    entropy,
			Banlist:    banlist,
			Masking:    Masking{CaptureGroups: []int{1}, Placeholder: "VALUE"},
		}
	}
	cases := []struct {
		name        string
		rule        Rule
		text        string
		shouldMatch bool
	}{
		{"luhn valid", vrule("luhn", []Validator{ValidatorLuhn}, 0, nil), "V:4111 1111 1111 1111", true},
		{"luhn invalid", vrule("luhn", []Validator{ValidatorLuhn}, 0, nil), "V:4111 1111 1111 1112", false},
		{"snils valid", vrule("snils", []Validator{ValidatorSNILS}, 0, nil), "V:112-233-445 95", true},
		{"snils invalid", vrule("snils", []Validator{ValidatorSNILS}, 0, nil), "V:112-233-445 96", false},
		{"inn person valid", vrule("innp", []Validator{ValidatorINNPerson}, 0, nil), "V:500100732259", true},
		{"inn person invalid", vrule("innp", []Validator{ValidatorINNPerson}, 0, nil), "V:500100732250", false},
		{"inn org valid", vrule("inno", []Validator{ValidatorINNOrg}, 0, nil), "V:7707083893", true},
		{"inn org invalid", vrule("inno", []Validator{ValidatorINNOrg}, 0, nil), "V:7707083894", false},
		{"ogrn valid", vrule("ogrn", []Validator{ValidatorOGRN}, 0, nil), "V:1027700132195", true},
		{"ogrn invalid", vrule("ogrn", []Validator{ValidatorOGRN}, 0, nil), "V:1027700132196", false},
		{"ogrnip valid", vrule("ogrnip", []Validator{ValidatorOGRNIP}, 0, nil), "V:304500116000157", true},
		{"ogrnip invalid", vrule("ogrnip", []Validator{ValidatorOGRNIP}, 0, nil), "V:304500116000158", false},
		{"iban valid", vrule("iban", []Validator{ValidatorIBANMod97}, 0, nil), "V:GB82 WEST 1234 5698 7654 32", true},
		{"iban invalid", vrule("iban", []Validator{ValidatorIBANMod97}, 0, nil), "V:GB82 WEST 1234 5698 7654 33", false},
		{"email valid", vrule("email", []Validator{ValidatorEmailASCII}, 0, nil), "V:person.name+tag@example.com", true},
		{"email invalid", vrule("email", []Validator{ValidatorEmailASCII}, 0, nil), "V:person@example", false},
		{"card valid", vrule("card", []Validator{ValidatorPaymentCard}, 0, nil), "V:4111 1111 1111 1111", true},
		{"card invalid luhn", vrule("card", []Validator{ValidatorPaymentCard}, 0, nil), "V:4111 1111 1111 1112", false},
		{"card shape no luhn", vrule("cardshape", []Validator{ValidatorPaymentCardNoLuhn}, 0, nil), "V:4111 1111 1111 1112", true},
		{"entropy low", vrule("entropy", []Validator{ValidatorEntropy}, 3.0, nil), "V:aaaaaaaaaaaaaaaa", false},
		{"entropy high", vrule("entropy", []Validator{ValidatorEntropy}, 3.0, nil), "V:a1b2c3d4e5f6g7h8", true},
		{"banlist rejects", vrule("ban", []Validator{ValidatorBanlist}, 0, []string{"password"}), "V:Password", false},
		{"banlist accepts", vrule("ban", []Validator{ValidatorBanlist}, 0, []string{"password"}), "V:hunter2!", true},
		{"banlist field directly", vrule("banfield", nil, 0, []string{"secret"}), "V:secret", false},
		{"ipv4", vrule("ip4", []Validator{ValidatorIPv4}, 0, nil), "V:8.8.8.8", true},
		{"ipv4 reject v6", vrule("ip4", []Validator{ValidatorIPv4}, 0, nil), "V:[2001:4860:4860::8888]", false},
		{"ipv6 bracketed", vrule("ip6", []Validator{ValidatorIPv6}, 0, nil), "V:[2001:4860:4860::8888]", true},
		{"ip public accepts", vrule("pub", []Validator{ValidatorIPPublic}, 0, nil), "V:8.8.8.8", true},
		{"ip public rejects private", vrule("pub", []Validator{ValidatorIPPublic}, 0, nil), "V:10.1.2.3", false},
		{"ip private accepts cidr", vrule("priv", []Validator{ValidatorIPPrivate}, 0, nil), "V:10.1.2.0/24", true},
		{"ip private rejects public", vrule("priv", []Validator{ValidatorIPPrivate}, 0, nil), "V:8.8.8.8", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rs := mustRuleset(t, tc.rule)
			masked, err := rs.Mask(context.Background(), tc.text)
			if err != nil {
				t.Fatalf("Mask: %v", err)
			}
			matched := len(masked.RuleIDs) > 0
			if matched != tc.shouldMatch {
				t.Fatalf("matched = %v, want %v; text=%q", matched, tc.shouldMatch, masked.Text)
			}
			if tc.shouldMatch && masked.Text != "V:<VALUE_1>" {
				t.Fatalf("masked text = %q", masked.Text)
			}
			if !tc.shouldMatch && masked.Text != tc.text {
				t.Fatalf("rejected candidate changed text: %q", masked.Text)
			}
		})
	}
}

func TestRulesetConfigErrors(t *testing.T) {
	base := Rule{ID: "r", Name: "r", Regex: `(a)`, Masking: Masking{CaptureGroups: []int{1}, Placeholder: "P"}}
	cases := []struct {
		name  string
		rules []Rule
	}{
		{"empty id", []Rule{func() Rule { r := base; r.ID = ""; return r }()}},
		{"duplicate id", []Rule{base, base}},
		{"empty regex", []Rule{func() Rule { r := base; r.Regex = ""; return r }()}},
		{"bad regex", []Rule{func() Rule { r := base; r.Regex = "("; return r }()}},
		{"unknown validator", []Rule{func() Rule { r := base; r.Validators = []Validator{"nope"}; return r }()}},
		{"empty placeholder", []Rule{func() Rule { r := base; r.Masking.Placeholder = ""; return r }()}},
		{"bad placeholder", []Rule{func() Rule { r := base; r.Masking.Placeholder = "bad-name"; return r }()}},
		{"long placeholder", []Rule{func() Rule { r := base; r.Masking.Placeholder = strings.Repeat("A", maxPlaceholderLen+1); return r }()}},
		{"capture group range", []Rule{func() Rule { r := base; r.Masking.CaptureGroups = []int{2}; return r }()}},
		{"capture group zero", []Rule{func() Rule { r := base; r.Masking.CaptureGroups = []int{0}; return r }()}},
		{"negative min length", []Rule{func() Rule { r := base; r.MinLength = -1; return r }()}},
		{"negative entropy", []Rule{func() Rule { r := base; r.Entropy = -1; return r }()}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := NewRuleset(tc.rules...); err == nil {
				t.Fatal("error expected")
			}
		})
	}
}

func TestRulesetCoalescesOverlapAndDeduplicates(t *testing.T) {
	rs := mustRuleset(t,
		Rule{ID: "a", DataType: Custom, Regex: `abcdef`, Masking: Masking{Placeholder: "A"}},
		Rule{ID: "b", DataType: Custom, Regex: `cdefghij`, Masking: Masking{Placeholder: "B"}},
	)
	masked, err := rs.Mask(context.Background(), "xxabcdefghijyy")
	if err != nil {
		t.Fatal(err)
	}
	if masked.Text != "xx<B_1>yy" {
		t.Fatalf("overlap result = %q, want union attributed to longer rule", masked.Text)
	}
	if len(masked.RuleIDs) != 1 || masked.RuleIDs[0] != "b" {
		t.Fatalf("rule IDs = %v, want [b]", masked.RuleIDs)
	}
	if got := masked.Mapping.Restore(masked.Text); got != "xxabcdefghijyy" {
		t.Fatalf("restore = %q", got)
	}

	email := mustRuleset(t, emailRule())
	dedup, err := email.Mask(context.Background(), "alice@example.com and alice@example.com")
	if err != nil {
		t.Fatal(err)
	}
	if dedup.Text != "<EMAIL_1> and <EMAIL_1>" {
		t.Fatalf("dedup result = %q", dedup.Text)
	}
	if dedup.Mapping.Len() != 1 {
		t.Fatalf("mapping len = %d, want 1", dedup.Mapping.Len())
	}
}

func TestRulesetSkipsExistingPlaceholderNumbers(t *testing.T) {
	rs := mustRuleset(t, emailRule())
	text := "existing <EMAIL_1> then alice@example.com"
	masked, err := rs.Mask(context.Background(), text)
	if err != nil {
		t.Fatal(err)
	}
	if masked.Text != "existing <EMAIL_1> then <EMAIL_2>" {
		t.Fatalf("masked = %q", masked.Text)
	}
	if got := masked.Mapping.Restore(masked.Text); got != text {
		t.Fatalf("restore = %q, want %q", got, text)
	}
}

func TestRulesetCaptureGroupsSelectFirstMatched(t *testing.T) {
	rs := mustRuleset(t, Rule{
		ID:       "pair",
		DataType: Custom,
		Regex:    `key=([a-z]+)|standalone-([0-9]+)`,
		Masking:  Masking{CaptureGroups: []int{1, 2}, Placeholder: "VAL"},
	})
	masked, err := rs.Mask(context.Background(), "key=abc standalone-42")
	if err != nil {
		t.Fatal(err)
	}
	if masked.Text != "key=<VAL_1> standalone-<VAL_2>" {
		t.Fatalf("masked = %q", masked.Text)
	}
}

func TestRulesetDetectContracts(t *testing.T) {
	rs := mustRuleset(t, emailRule())
	finding, err := rs.Detect(context.Background(), "nothing here")
	if err != nil {
		t.Fatal(err)
	}
	if finding.Action != ActionNone || finding.Masked != "nothing here" {
		t.Fatalf("no-match finding = %+v", finding)
	}
	finding, err = rs.Detect(context.Background(), "alice@example.com")
	if err != nil {
		t.Fatal(err)
	}
	if finding.Action != ActionMask || finding.Masked != "<EMAIL_1>" {
		t.Fatalf("match finding = %+v", finding)
	}
	if finding.Mapping.Restore(finding.Masked) != "alice@example.com" {
		t.Fatal("finding mapping does not restore")
	}
}

func TestMappingRestoreJSONEscapesAndLeavesUnknownTokens(t *testing.T) {
	m := &Mapping{values: map[string]string{
		"<T_1>": "a\"b\nc\\d",
		"<T_2>": "original",
	}}
	raw := `{"x":"<T_1>","y":"<T_9>","z":"<T_2>"}`
	got := m.RestoreJSON(raw)
	if !json.Valid([]byte(got)) {
		t.Fatalf("RestoreJSON produced invalid JSON: %s", got)
	}
	var decoded map[string]string
	if err := json.Unmarshal([]byte(got), &decoded); err != nil {
		t.Fatal(err)
	}
	if decoded["x"] != "a\"b\nc\\d" || decoded["y"] != "<T_9>" || decoded["z"] != "original" {
		t.Fatalf("decoded = %#v; raw = %s", decoded, got)
	}
	if got := m.Restore("<T_9>"); got != "<T_9>" {
		t.Fatalf("unknown restore = %q", got)
	}
	var nilMapping *Mapping
	if nilMapping.Restore("x") != "x" || nilMapping.Len() != 0 {
		t.Fatal("nil mapping is not identity")
	}
}

func TestRestorerStreamingSplitAndFlush(t *testing.T) {
	m := &Mapping{values: map[string]string{"<EMAIL_1>": "alice@example.com"}}
	r := NewRestorer(m, false)
	var out strings.Builder
	out.WriteString(r.Write("hi <EMA"))
	out.WriteString(r.Write("IL_1"))
	out.WriteString(r.Write(">!"))
	out.WriteString(r.Flush())
	if got := out.String(); got != "hi alice@example.com!" {
		t.Fatalf("stream restore = %q", got)
	}

	// An incomplete token at end of stream is emitted literally, not dropped.
	r2 := NewRestorer(m, false)
	if got := r2.Write("tail <EMAIL_1"); got != "tail " {
		t.Fatalf("partial write = %q", got)
	}
	if got := r2.Flush(); got != "<EMAIL_1" {
		t.Fatalf("flush = %q", got)
	}

	// Unknown tokens are kept even when split.
	r3 := NewRestorer(m, false)
	if got := r3.Write("x <KNOWN_") + r3.Write("7> y") + r3.Flush(); got != "x <KNOWN_7> y" {
		t.Fatalf("unknown split = %q", got)
	}

	// A long run of word characters after '<' must not buffer forever.
	huge := "<" + strings.Repeat("a", maxTokenLen*20)
	r4 := NewRestorer(m, false)
	if got := r4.Write(huge); got != huge {
		t.Fatalf("huge write length = %d, want %d", len(got), len(huge))
	}
	if got := r4.Flush(); got != "" {
		t.Fatalf("flush after huge = %q", got)
	}
}

func TestBuiltinIBANMatchesLowercase(t *testing.T) {
	rs, err := NewBuiltinRuleset()
	if err != nil {
		t.Fatalf("NewBuiltinRuleset: %v", err)
	}
	for _, text := range []string{
		"iban gb82 west 1234 5698 7654 32",
		"iban gb82west12345698765432",
		"iban GB82 west 1234 5698 7654 32",
	} {
		t.Run(text, func(t *testing.T) {
			masked, err := rs.Mask(context.Background(), text)
			if err != nil {
				t.Fatalf("Mask: %v", err)
			}
			if !strings.Contains(masked.Text, "<IBAN_1>") {
				t.Fatalf("Mask(%q) = %q, want <IBAN_1>; rules=%v", text, masked.Text, masked.RuleIDs)
			}
			if len(masked.RuleIDs) != 1 || masked.RuleIDs[0] != "pii.fin.iban" {
				t.Fatalf("rule IDs = %v, want [pii.fin.iban]", masked.RuleIDs)
			}
			if got := masked.Mapping.Restore(masked.Text); got != text {
				t.Fatalf("Restore(Mask(text)) = %q, want %q", got, text)
			}
		})
	}
}

func TestRuleKeywordsFilterMatches(t *testing.T) {
	rs := mustRuleset(t, Rule{
		ID:       "kw.invoice-token",
		Name:     "kw.invoice-token",
		DataType: Custom,
		Regex:    `TOK-[0-9]{4}`,
		Keywords: []string{"invoice"},
		Masking:  Masking{Placeholder: "TOKEN"},
	})
	ctx := context.Background()
	for _, text := range []string{"TOK-1234", "no keyword TOK-5678"} {
		masked, err := rs.Mask(ctx, text)
		if err != nil {
			t.Fatalf("Mask(%q): %v", text, err)
		}
		if masked.Text != text || len(masked.RuleIDs) != 0 {
			t.Fatalf("Mask(%q) = %q rules=%v, want no match without keyword", text, masked.Text, masked.RuleIDs)
		}
	}
	for _, text := range []string{"invoice TOK-1234", "INVOICE TOK-5678"} {
		masked, err := rs.Mask(ctx, text)
		if err != nil {
			t.Fatalf("Mask(%q): %v", text, err)
		}
		if !strings.Contains(masked.Text, "<TOKEN_1>") {
			t.Fatalf("Mask(%q) = %q, want <TOKEN_1>", text, masked.Text)
		}
		if len(masked.RuleIDs) != 1 || masked.RuleIDs[0] != "kw.invoice-token" {
			t.Fatalf("rule IDs = %v, want [kw.invoice-token]", masked.RuleIDs)
		}
		if got := masked.Mapping.Restore(masked.Text); got != text {
			t.Fatalf("Restore(Mask(text)) = %q, want %q", got, text)
		}
	}
}

func TestPlaceholderIndexBound(t *testing.T) {
	t.Run("restore rejects oversized index", func(t *testing.T) {
		m := &Mapping{values: map[string]string{
			"<P_1000000000>": "at-bound",
			"<P_1000000001>": "over-bound",
			"<P_1>":          "small",
		}}
		got := m.Restore("<P_1000000001> <P_1000000000> <P_1>")
		want := "<P_1000000001> at-bound small"
		if got != want {
			t.Fatalf("Restore = %q, want %q", got, want)
		}
	})
	t.Run("mask ignores oversized literal when numbering", func(t *testing.T) {
		rs := mustRuleset(t, emailRule())
		text := "pre <EMAIL_1000000001> alice@example.com"
		masked, err := rs.Mask(context.Background(), text)
		if err != nil {
			t.Fatalf("Mask: %v", err)
		}
		want := "pre <EMAIL_1000000001> <EMAIL_1>"
		if masked.Text != want {
			t.Fatalf("masked = %q, want %q", masked.Text, want)
		}
		if got := masked.Mapping.Restore(masked.Text); got != text {
			t.Fatalf("Restore = %q, want %q", got, text)
		}
	})
}

func TestRulesetMaskContextCanceled(t *testing.T) {
	rs := mustRuleset(t, emailRule())
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := rs.Mask(ctx, "alice@example.com"); err == nil {
		t.Fatal("canceled context accepted")
	}
	if _, err := rs.Detect(ctx, "alice@example.com"); err == nil {
		t.Fatal("canceled Detect accepted")
	}
	var nilRuleset *Ruleset
	if _, err := nilRuleset.Mask(context.Background(), "x"); err == nil {
		t.Fatal("nil ruleset accepted")
	}
}
