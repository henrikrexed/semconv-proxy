package suggest

import (
	"regexp"
	"strings"
)

// piiMatch is the outcome of PII detection for one attribute.
type piiMatch struct {
	category string   // human-readable data class, e.g. "email", "credential"
	source   string   // "name" or "value"
	detail   string   // short phrase for the card rationale
	pattern  string   // the value pattern that matched, when source == "value"
	severity Severity // high for clearly-personal/secret data, medium for network identifiers
}

// piiNameSegment maps an exact dot/underscore/hyphen segment of an attribute
// name to a data category. Exact-segment matching avoids false positives like
// "description" matching "ip" or "zip" matching a postal field spuriously.
var piiNameSegment = map[string]string{
	"email":         "email",
	"mail":          "email",
	"phone":         "phone",
	"msisdn":        "phone",
	"ssn":           "national-id",
	"nino":          "national-id",
	"passport":      "passport",
	"password":      "credential",
	"passwd":        "credential",
	"pwd":           "credential",
	"secret":        "credential",
	"token":         "credential",
	"apikey":        "credential",
	"authorization": "credential",
	"cookie":        "credential",
	"cvv":           "payment",
	"iban":          "payment",
	"imei":          "device-id",
	"imsi":          "device-id",
}

// piiNameSubstring matches against the attribute name with separators removed,
// catching compound tokens like "creditcard" (credit.card, credit_card) that a
// single segment would miss.
var piiNameSubstring = []struct {
	needle   string
	category string
}{
	{"creditcard", "payment"},
	{"cardnumber", "payment"},
	{"socialsecurity", "national-id"},
	{"nationalid", "national-id"},
	{"emailaddress", "email"},
	{"phonenumber", "phone"},
	{"ipaddress", "network"},
	{"accesstoken", "credential"},
	{"authtoken", "credential"},
	{"apikey", "credential"},
	{"firstname", "name"},
	{"lastname", "name"},
	{"fullname", "name"},
}

// Value patterns, anchored so a whole value must look like the class. These run
// against the tracker's sampled top values.
var (
	emailValueRe = regexp.MustCompile(`(?i)^[^@\s]+@[^@\s]+\.[^@\s]{2,}$`)
	jwtValueRe   = regexp.MustCompile(`^eyJ[A-Za-z0-9_-]+\.eyJ[A-Za-z0-9_-]+\.[A-Za-z0-9_-]+$`)
	ipv4ValueRe  = regexp.MustCompile(`^(?:(?:25[0-5]|2[0-4]\d|1?\d?\d)\.){3}(?:25[0-5]|2[0-4]\d|1?\d?\d)$`)
	ccDigitsRe   = regexp.MustCompile(`^[0-9][0-9 -]{11,21}[0-9]$`)
)

// categorySeverity returns the severity for a detected category. Clearly
// personal or secret data is high; a network identifier such as an IP is
// medium.
func categorySeverity(category string) Severity {
	if category == "network" {
		return SeverityMedium
	}
	return SeverityHigh
}

// detectPII reports whether an attribute looks like it carries personal or
// secret data, by its name and by its sampled values. Name matches take
// precedence (they describe intent); value matches corroborate otherwise-opaque
// names. Returns the richest single match.
func detectPII(name string, sampleValues []string) (piiMatch, bool) {
	if m, ok := matchName(name); ok {
		return m, true
	}
	return matchValues(sampleValues)
}

func matchName(name string) (piiMatch, bool) {
	lower := strings.ToLower(name)

	for _, seg := range strings.FieldsFunc(lower, func(r rune) bool {
		return r == '.' || r == '_' || r == '-'
	}) {
		if cat, ok := piiNameSegment[seg]; ok {
			return piiMatch{
				category: cat,
				source:   "name",
				detail:   "a " + cat + " field by name",
				severity: categorySeverity(cat),
			}, true
		}
	}

	stripped := strings.NewReplacer(".", "", "_", "", "-", "").Replace(lower)
	for _, s := range piiNameSubstring {
		if strings.Contains(stripped, s.needle) {
			return piiMatch{
				category: s.category,
				source:   "name",
				detail:   "a " + s.category + " field by name",
				severity: categorySeverity(s.category),
			}, true
		}
	}
	return piiMatch{}, false
}

func matchValues(values []string) (piiMatch, bool) {
	for _, v := range values {
		v = strings.TrimSpace(v)
		if v == "" {
			continue
		}
		switch {
		case emailValueRe.MatchString(v):
			return piiMatch{category: "email", source: "value", detail: "an email address", pattern: "email", severity: SeverityHigh}, true
		case jwtValueRe.MatchString(v):
			return piiMatch{category: "credential", source: "value", detail: "a JWT / bearer token", pattern: "jwt", severity: SeverityHigh}, true
		case ccDigitsRe.MatchString(v) && luhnValid(v):
			return piiMatch{category: "payment", source: "value", detail: "a payment card number", pattern: "credit-card", severity: SeverityHigh}, true
		case ipv4ValueRe.MatchString(v):
			return piiMatch{category: "network", source: "value", detail: "an IP address", pattern: "ipv4", severity: SeverityMedium}, true
		}
	}
	return piiMatch{}, false
}

// luhnValid runs the Luhn checksum over the digits of s, ignoring spaces and
// dashes. It keeps the credit-card heuristic from firing on arbitrary long
// digit strings ( order ids, timestamps) that happen to be the right length.
func luhnValid(s string) bool {
	var digits []int
	for _, r := range s {
		if r >= '0' && r <= '9' {
			digits = append(digits, int(r-'0'))
		}
	}
	if len(digits) < 13 || len(digits) > 19 {
		return false
	}
	sum := 0
	double := false
	for i := len(digits) - 1; i >= 0; i-- {
		d := digits[i]
		if double {
			d *= 2
			if d > 9 {
				d -= 9
			}
		}
		sum += d
		double = !double
	}
	return sum%10 == 0
}
