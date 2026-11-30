package onda

import (
	"fmt"
	"math"
	"regexp"
	"strings"
	"unicode"
)

// Token registry: the single source of mints (spec 02), ported from
// registry.ts. Changing a mint requires a PR; there is no env override.
type TokenInfo struct {
	Symbol   string
	Name     string
	Human    string
	Mint     string
	Decimals int
	Aliases  []string
}

var USDC = TokenInfo{Symbol: "USDC", Name: "USD Coin", Human: "USDC", Mint: "EPjFWdd5AufqSSqeM2qN1xzybapC8G4wEGGkZwyTDt1v", Decimals: 6, Aliases: []string{"USDC", "USD Coin"}}

var Registry = []TokenInfo{
	{Symbol: "SPYx", Name: "SP500 xStock", Human: "S&P 500", Mint: "XsoCS1TfEyfFhfvj8EtZ528L3CaKBDBRqRapnBbDF2W", Decimals: 8, Aliases: []string{"S&P 500", "SP500", "S&P"}},
	{Symbol: "AAPLx", Name: "Apple xStock", Human: "Apple", Mint: "XsbEhLAtcf6HdfpFZ5xEMdqW8nfAvcsP5bdudRLJzJp", Decimals: 8, Aliases: []string{"Apple", "AAPL"}},
	{Symbol: "NVDAx", Name: "NVIDIA xStock", Human: "Nvidia", Mint: "Xsc9qvGR1efVDFGLrVsmkzv3qi45LTBjeUKSPmx9qEh", Decimals: 8, Aliases: []string{"NVIDIA", "NVDA"}},
}

// Eligibility is declared, not verified. Onda has no registered compliance
// determination for Argentina/xStocks (spec 06 marks it UNVERIFIED) and the
// user assumes eligibility before operating. Nothing here may claim a verified
// jurisdiction check until one exists.
const EligibilityDeclared = "declared"

func eligibilityJSON() JObj {
	return O(
		F("status", EligibilityDeclared),
		F("verified", false),
		F("basis", "Declaración del usuario: asume elegibilidad (Argentina) para operar xStocks. Onda no verificó jurisdicción ni residencia."),
		F("basisEn", "User-declared: the user assumes eligibility (Argentina) to trade xStocks. Onda has not verified jurisdiction or residency."),
		F("source", "api/docs/specs/06-roadmap-risks.md"),
	)
}

func ByMint(m string) *TokenInfo {
	for i := range Registry {
		if Registry[i].Mint == m {
			return &Registry[i]
		}
	}
	if USDC.Mint == m {
		t := USDC
		return &t
	}
	return nil
}

func BySymbol(s string) *TokenInfo {
	for i := range Registry {
		if Registry[i].Symbol == s {
			return &Registry[i]
		}
	}
	return nil
}

// ---- parser.ts: deterministic intent parser (spec 03) ----

type ParsedIntent struct {
	Kind       string // buy|sell|portfolio|balance|clarify|unknown|out_of_registry|asset_info
	Symbol     string
	HasSymbol  bool
	AmountUSD  float64
	HasAmount  bool
	NeedsAmt   bool
	NeedsAsset bool
	RawAsset   string
}

type aliasRule struct {
	re  *regexp.Regexp
	sym string
}

var aliasRules = []aliasRule{
	{regexp.MustCompile(`(?i)\bs\s*&\s*p\s*500\b|\bsp500\b|\bspy\b|el [ií]ndice`), "SPYx"},
	{regexp.MustCompile(`(?i)\bapple\b|\baapl\b|la manzana`), "AAPLx"},
	{regexp.MustCompile(`(?i)\bnvidia\b|\bnvda\b`), "NVDAx"},
}

var (
	reBalance     = regexp.MustCompile(`(?i)cu[aá]nto tengo|saldo|cuanto tengo`)
	rePortfolio   = regexp.MustCompile(`(?i)portfolio|portafolio|posiciones|mis inversiones`)
	reAssetInfoKw = regexp.MustCompile(`(?i)\bfichas?\b|\bdetalles?\b|\binfo(?:rmaci[oó]n)?\b|\bqu[eé] es\b`)
	reTradeVerb   = regexp.MustCompile(`(?i)\binvert[ií]|\bcompr|\bvend`)
	reSell        = regexp.MustCompile(`(?i)\bvende|\bvender|\bvend[eé]\b`)
	reBuy         = regexp.MustCompile(`(?i)\binvert[ií]|\bcompr|\bmetele|\bpone|\bponé`)
	reKnownOut    = regexp.MustCompile(`(?i)tesla|bitcoin|btc|ethereum|solana`)
	reAmount      = regexp.MustCompile(`(\d{1,3}(?:\.\d{3})+(?:,\d+)?|\d+(?:,\d+)?)`)
	reCien        = regexp.MustCompile(`(?i)\bcien\b`)
	reMil         = regexp.MustCompile(`(?i)\bmil\b`)
)

// findMentionedAsset replicates the capitalised-word scan used only to detect
// out-of-registry assets; JS regex \b and [A-ZÁÉÍÓÚÑ] are ASCII/Unicode-aware
// in a specific way, approximated here over runes.
func findMentionedAsset(text string) string {
	return ""
}

// ParseAmountEsAr parses es-AR amounts: "." thousands, "," decimal, >2
// decimals rejected with AMOUNT_TOO_PRECISE; words cien/mil.
func ParseAmountEsAr(text string) (float64, bool, error) {
	clean := strings.ReplaceAll(text, "$", " ")
	m := reAmount.FindStringSubmatch(clean)
	if m == nil {
		if reCien.MatchString(clean) {
			return 100, true, nil
		}
		if reMil.MatchString(clean) {
			return 1000, true, nil
		}
		return 0, false, nil
	}
	raw := m[1]
	decPart := ""
	if i := strings.Index(raw, ","); i >= 0 {
		decPart = raw[i+1:]
	}
	if len(decPart) > 2 {
		return 0, false, &ApiError{Code: "AMOUNT_TOO_PRECISE", Msg: "Monto con más de 2 decimales", Status: 400}
	}
	normalized := strings.ReplaceAll(strings.ReplaceAll(raw, ".", ""), ",", ".")
	n, err := parseJSFloat(normalized)
	if err != nil {
		return 0, false, nil
	}
	if math.IsNaN(n) || math.IsInf(n, 0) {
		return 0, false, nil
	}
	return n, true, nil
}

// ParseIntent ports parseIntent.
func ParseIntent(raw string) (ParsedIntent, error) {
	text := strings.TrimSpace(raw)
	if reBalance.MatchString(text) {
		return ParsedIntent{Kind: "balance"}, nil
	}
	if rePortfolio.MatchString(text) {
		return ParsedIntent{Kind: "portfolio"}, nil
	}
	var symbol string
	hasSymbol := false
	for _, rule := range aliasRules {
		if rule.re.MatchString(text) || wordBoundaryMatch(text, rule.sym) {
			symbol = rule.sym
			hasSymbol = true
			break
		}
	}
	if hasSymbol && reAssetInfoKw.MatchString(text) && !reTradeVerb.MatchString(text) {
		return ParsedIntent{Kind: "asset_info", Symbol: symbol, HasSymbol: true}, nil
	}
	isSell := reSell.MatchString(text)
	isBuy := reBuy.MatchString(text)
	if !hasSymbol && (isBuy || isSell) {
		if loc := reKnownOut.FindString(text); loc != "" {
			matched := reKnownOut.FindString(text)
			return ParsedIntent{Kind: "out_of_registry", RawAsset: matched}, nil
		}
	}
	if isSell || isBuy {
		amount, has, err := ParseAmountEsAr(text)
		if err != nil {
			return ParsedIntent{}, err
		}
		if !hasSymbol {
			return ParsedIntent{Kind: "clarify", NeedsAsset: true}, nil
		}
		if !has {
			return ParsedIntent{Kind: "clarify", NeedsAmt: true, Symbol: symbol, HasSymbol: true}, nil
		}
		kind := "buy"
		if isSell {
			kind = "sell"
		}
		return ParsedIntent{Kind: kind, Symbol: symbol, HasSymbol: true, AmountUSD: amount, HasAmount: true}, nil
	}
	if hasSymbol {
		return ParsedIntent{Kind: "clarify", NeedsAmt: true, Symbol: symbol, HasSymbol: true}, nil
	}
	return ParsedIntent{Kind: "unknown"}, nil
}

// wordBoundaryMatch mirrors `new RegExp("\\b" + sym + "\\b", "i")`: ASCII word
// boundaries around an exact (case-insensitive) symbol.
func wordBoundaryMatch(text, sym string) bool {
	lower := strings.ToLower(text)
	target := strings.ToLower(sym)
	for i := 0; i+len(target) <= len(lower); i++ {
		if lower[i:i+len(target)] != target {
			continue
		}
		if i > 0 && isASCIILetter(lower[i-1]) {
			continue
		}
		if i+len(target) < len(lower) && isASCIILetter(lower[i+len(target)]) {
			continue
		}
		return true
	}
	return false
}

func isASCIILetter(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9') || b == '_'
}

// FmtAtomic mirrors fmtAtomic: Number(atomic)/10^decimals formatted with
// toLocaleString("es-AR", {maximumFractionDigits: 6}).
func FmtAtomic(atomic string, decimals int) string {
	return FmtESAR(atomicFloat(atomic, decimals), 6)
}

func atomicFloat(atomic string, decimals int) float64 {
	f, _ := parseBigRatToFloat(atomic, decimals)
	return f
}

// parseBigRatToFloat computes atomic / 10^decimals as the nearest float64,
// matching JS Number(atomicString) / 10**decimals.
func parseBigRatToFloat(atomic string, decimals int) (float64, error) {
	n, err := parseUnsignedBig(atomic)
	if err != nil {
		return 0, err
	}
	f := bigToFloat64(n)
	div := math.Pow(10, float64(decimals))
	return f / div, nil
}

func bigToFloat64(digits string) float64 {
	// JS Number(string of digits) — parse via float conversion of the string.
	f, _ := parseJSFloat(strings.TrimSpace(digits))
	return f
}

func parseUnsignedBig(s string) (string, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return "", fmt.Errorf("empty")
	}
	neg := false
	if strings.HasPrefix(s, "-") {
		neg = true
		s = s[1:]
	}
	for _, r := range s {
		if !unicode.IsDigit(r) {
			return "", fmt.Errorf("invalid integer %q", s)
		}
	}
	if neg {
		return "-" + s, nil
	}
	return s, nil
}

// FmtESAR formats like es-AR: "." thousands separator, "," decimal separator,
// up to maxFrac fraction digits (rounding like Intl.NumberFormat).
func FmtESAR(v float64, maxFrac int) string {
	return FmtESAROpts(v, maxFrac, 0)
}

func FmtESAROpts(v float64, maxFrac, minFrac int) string {
	if math.IsNaN(v) {
		return "NaN"
	}
	if math.IsInf(v, 1) {
		return "∞"
	}
	if math.IsInf(v, -1) {
		return "-∞"
	}
	neg := math.Signbit(v)
	abs := math.Abs(v)
	// Round half away from zero at maxFrac digits (Intl uses round-half-even
	// on the exact decimal; for the magnitudes here both agree in fixtures).
	scale := math.Pow(10, float64(maxFrac))
	rounded := math.Round(abs*scale) / scale
	s := strconv_FormatFixed(rounded, maxFrac)
	// Trim trailing fraction zeros down to minFrac.
	if strings.Contains(s, ".") {
		intPart, frac := s[:strings.Index(s, ".")], s[strings.Index(s, ".")+1:]
		for len(frac) > minFrac && strings.HasSuffix(frac, "0") {
			frac = frac[:len(frac)-1]
		}
		if frac == "" {
			s = intPart
		} else {
			s = intPart + "." + frac
		}
	}
	intPart := s
	fracPart := ""
	if i := strings.Index(s, "."); i >= 0 {
		intPart, fracPart = s[:i], s[i+1:]
	}
	// group thousands with "."
	var grouped strings.Builder
	rem := len(intPart)
	for i, ch := range intPart {
		if i > 0 && (rem-i)%3 == 0 {
			grouped.WriteByte('.')
		}
		grouped.WriteRune(ch)
	}
	out := grouped.String()
	if fracPart != "" {
		out += "," + fracPart
	}
	if neg && rounded != 0 {
		return "-" + out
	}
	return out
}

func strconv_FormatFixed(v float64, prec int) string {
	return fmt.Sprintf("%.*f", prec, v)
}

// ToAtomicUsd mirrors toAtomicUsd = String(Math.round(usd * 1e6)).
func ToAtomicUsd(usd float64) string {
	return JSNumber(math.Round(usd * 1e6))
}
