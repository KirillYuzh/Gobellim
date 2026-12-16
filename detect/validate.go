package detect

import (
	"math"
	"net/netip"
	"strings"
)

func digitsOnly(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		if s[i] >= '0' && s[i] <= '9' {
			b.WriteByte(s[i])
		}
	}
	return b.String()
}

func luhnValid(digits string) bool {
	if digits == "" {
		return false
	}
	for i := 0; i < len(digits); i++ {
		if digits[i] < '0' || digits[i] > '9' {
			return false
		}
	}
	sum := 0
	n := len(digits)
	parity := n % 2
	for i := 0; i < n; i++ {
		d := int(digits[i] - '0')
		if i%2 == parity {
			d *= 2
			if d > 9 {
				d -= 9
			}
		}
		sum += d
	}
	return sum%10 == 0
}

func snilsChecksum(nine string) string {
	if len(nine) != 9 {
		return "00"
	}
	sum := 0
	for i := 0; i < 9; i++ {
		sum += int(nine[i]-'0') * (9 - i)
	}
	checksum := sum % 101
	if checksum > 99 {
		checksum = 0
	}
	return string([]byte{byte('0' + checksum/10), byte('0' + checksum%10)})
}

func snilsValid(digits string) bool {
	if len(digits) != 11 {
		return false
	}
	for i := 0; i < len(digits); i++ {
		if digits[i] < '0' || digits[i] > '9' {
			return false
		}
	}
	checksum := snilsChecksum(digits[:9])
	return digits[9] == checksum[0] && digits[10] == checksum[1]
}

func weightedChecksum(digits []int, weights []int) int {
	sum := 0
	for i, weight := range weights {
		sum += digits[i] * weight
	}
	return (sum % 11) % 10
}

func innPersonValid(digits string) bool {
	if len(digits) != 12 {
		return false
	}
	for i := 0; i < len(digits); i++ {
		if digits[i] < '0' || digits[i] > '9' {
			return false
		}
	}
	d := make([]int, 12)
	for i := 0; i < 12; i++ {
		d[i] = int(digits[i] - '0')
	}
	c1 := weightedChecksum(d[:10], []int{7, 2, 4, 10, 3, 5, 9, 4, 6, 8})
	if d[10] != c1 {
		return false
	}
	c2 := weightedChecksum(d[:11], []int{3, 7, 2, 4, 10, 3, 5, 9, 4, 6, 8})
	return d[11] == c2
}

func innOrgValid(digits string) bool {
	if len(digits) != 10 {
		return false
	}
	for i := 0; i < len(digits); i++ {
		if digits[i] < '0' || digits[i] > '9' {
			return false
		}
	}
	d := make([]int, 10)
	for i := 0; i < 10; i++ {
		d[i] = int(digits[i] - '0')
	}
	return d[9] == weightedChecksum(d[:9], []int{2, 4, 10, 3, 5, 9, 4, 6, 8})
}

func ogrnValid(digits string) bool {
	if len(digits) != 13 {
		return false
	}
	for i := 0; i < len(digits); i++ {
		if digits[i] < '0' || digits[i] > '9' {
			return false
		}
	}
	var n int64
	for i := 0; i < 12; i++ {
		n = n*10 + int64(digits[i]-'0')
	}
	return byte('0'+n%11%10) == digits[12]
}

func ogrnipValid(digits string) bool {
	if len(digits) != 15 {
		return false
	}
	for i := 0; i < len(digits); i++ {
		if digits[i] < '0' || digits[i] > '9' {
			return false
		}
	}
	remainder := 0
	for i := 0; i < 14; i++ {
		remainder = (remainder*10 + int(digits[i]-'0')) % 13
	}
	return byte('0'+remainder%10) == digits[14]
}

func ibanValid(raw string) bool {
	s := strings.ToUpper(strings.ReplaceAll(raw, " ", ""))
	if len(s) < 15 || len(s) > 34 {
		return false
	}
	remainder := 0
	for i := 0; i < len(s); i++ {
		c := s[(i+4)%len(s)]
		switch {
		case c >= '0' && c <= '9':
			remainder = (remainder*10 + int(c-'0')) % 97
		case c >= 'A' && c <= 'Z':
			remainder = (remainder*100 + int(c-'A') + 10) % 97
		default:
			return false
		}
	}
	return remainder == 1
}

func emailASCIIValid(candidate string) bool {
	s := strings.TrimSpace(candidate)
	if s == "" || len(s) > 254 {
		return false
	}
	local, domain, ok := strings.Cut(s, "@")
	if !ok || local == "" || domain == "" {
		return false
	}
	if strings.Contains(local, "..") || local[0] == '.' || local[len(local)-1] == '.' {
		return false
	}
	if len(local) > 64 || len(domain) > 253 {
		return false
	}
	for _, part := range strings.Split(local, ".") {
		if part == "" {
			return false
		}
		for _, c := range part {
			if !isASCIILocalPartChar(c) {
				return false
			}
		}
	}
	labels := strings.Split(domain, ".")
	if len(labels) < 2 {
		return false
	}
	for i, label := range labels {
		if len(label) == 0 || len(label) > 63 {
			return false
		}
		if label[0] == '-' || label[len(label)-1] == '-' {
			return false
		}
		for _, c := range label {
			if !isASCIIDomainChar(c) {
				return false
			}
		}
		if i == len(labels)-1 && !isAlpha(label) {
			return false
		}
	}
	return true
}

func paymentCardValid(digits string) bool {
	return paymentCardShape(digits) && luhnValid(digits)
}

func paymentCardShape(digits string) bool {
	if !allDigits(digits) || len(digits) < 13 || len(digits) > 19 {
		return false
	}
	switch {
	case strings.HasPrefix(digits, "4"):
		return len(digits) == 13 || len(digits) == 16 || len(digits) == 19
	case strings.HasPrefix(digits, "34"), strings.HasPrefix(digits, "37"):
		return len(digits) == 15
	case prefixInRange(digits, 2, 51, 55), prefixInRange(digits, 4, 2221, 2720):
		return len(digits) == 16
	case strings.HasPrefix(digits, "6011"), prefixInRange(digits, 3, 644, 649), strings.HasPrefix(digits, "65"):
		return len(digits) >= 16 && len(digits) <= 19
	case strings.HasPrefix(digits, "62"):
		return len(digits) >= 16 && len(digits) <= 19
	case prefixInRange(digits, 4, 2200, 2204):
		return len(digits) >= 16 && len(digits) <= 19
	default:
		return false
	}
}

func parseIPCandidate(candidate string) (netip.Addr, bool) {
	s := strings.TrimSpace(candidate)
	if s == "" {
		return netip.Addr{}, false
	}
	if p, err := netip.ParsePrefix(s); err == nil {
		return p.Addr().Unmap(), true
	}
	s = strings.Trim(s, "[]")
	addr, err := netip.ParseAddr(s)
	if err != nil {
		return netip.Addr{}, false
	}
	return addr.Unmap(), true
}

func isPrivateOrLocal(addr netip.Addr) bool {
	return addr.IsPrivate() ||
		addr.IsLoopback() ||
		addr.IsMulticast() ||
		addr.IsLinkLocalUnicast() ||
		addr.IsLinkLocalMulticast() ||
		addr.IsInterfaceLocalMulticast() ||
		addr.IsUnspecified()
}

func allDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func prefixInRange(s string, prefixLen, minValue, maxValue int) bool {
	if len(s) < prefixLen {
		return false
	}
	n := 0
	for i := 0; i < prefixLen; i++ {
		c := s[i]
		if c < '0' || c > '9' {
			return false
		}
		n = n*10 + int(c-'0')
	}
	return n >= minValue && n <= maxValue
}

func isASCIILocalPartChar(c rune) bool {
	switch {
	case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9':
		return true
	}
	switch c {
	case '!', '#', '$', '%', '&', '\'', '*', '+', '-', '/', '=', '?', '^', '_', '`', '{', '|', '}', '~':
		return true
	default:
		return false
	}
}

func isASCIIDomainChar(c rune) bool {
	return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-'
}

func isAlpha(s string) bool {
	for _, c := range s {
		if (c < 'a' || c > 'z') && (c < 'A' || c > 'Z') {
			return false
		}
	}
	return s != ""
}

func shannonEntropy(s string) float64 {
	if len(s) == 0 {
		return 0
	}
	ascii := true
	for i := 0; i < len(s); i++ {
		if s[i] > 127 {
			ascii = false
			break
		}
	}
	if ascii {
		var freq [256]int
		for i := 0; i < len(s); i++ {
			freq[s[i]]++
		}
		n := float64(len(s))
		var entropy float64
		for _, count := range freq {
			if count == 0 {
				continue
			}
			p := float64(count) / n
			entropy -= p * math.Log2(p)
		}
		return entropy
	}
	freq := make(map[rune]int)
	for _, c := range s {
		freq[c]++
	}
	n := float64(len([]rune(s)))
	var entropy float64
	for _, count := range freq {
		p := float64(count) / n
		entropy -= p * math.Log2(p)
	}
	return entropy
}

func validatorKnown(v Validator) bool {
	switch v {
	case ValidatorLuhn,
		ValidatorSNILS,
		ValidatorINNPerson,
		ValidatorINNOrg,
		ValidatorOGRN,
		ValidatorOGRNIP,
		ValidatorIBANMod97,
		ValidatorEmailASCII,
		ValidatorPaymentCard,
		ValidatorPaymentCardNoLuhn,
		ValidatorEntropy,
		ValidatorBanlist,
		ValidatorIPv4,
		ValidatorIPv6,
		ValidatorIPPublic,
		ValidatorIPPrivate:
		return true
	default:
		return false
	}
}
