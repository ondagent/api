package onda

import "sync"

// CuratedAssetInfo mirrors asset-info.ts (DIN-26): slow, sourced fields only.
type CuratedAssetInfo struct {
	Issuer           string
	UnderlyingTicker string
	UnderlyingName   string
	AssetType        string // etf|stock
	Exchange         string
	Sector           string
	InceptionDate    string
	InceptionLabel   string // ipo|inception
	ExpenseRatioPct  *float64
	DividendYieldPct *float64
	Description      string
	DescriptionEn    string
	SourceName       string
	SourceUrl        string
	AsOf             string
}

func f64p(v float64) *float64 { return &v }

var CuratedAssetInfoBySymbol = map[string]*CuratedAssetInfo{
	"SPYx": {
		Issuer: "Backed Finance (xStocks)", UnderlyingTicker: "SPY", UnderlyingName: "SPDR S&P 500 ETF Trust",
		AssetType: "etf", Exchange: "NYSE Arca", Sector: "Broad market equity index (S&P 500)",
		InceptionDate: "1993-01-22", InceptionLabel: "inception", ExpenseRatioPct: f64p(0.0945), DividendYieldPct: nil,
		Description:   "ETF que replica el índice S&P 500 (las 500 mayores empresas listadas en EE. UU.). SPYx es el token xStocks respaldado 1:1 por SPY.",
		DescriptionEn: "ETF tracking the S&P 500 index (the 500 largest US-listed companies). SPYx is the xStocks token backed 1:1 by SPY.",
		SourceName:    "State Street SPDR / xStocks", SourceUrl: "https://www.ssga.com/us/en/intermediary/etfs/spdr-sp-500-etf-trust-spy", AsOf: "2026-11-27",
	},
	"AAPLx": {
		Issuer: "Backed Finance (xStocks)", UnderlyingTicker: "AAPL", UnderlyingName: "Apple Inc.",
		AssetType: "stock", Exchange: "NASDAQ", Sector: "Technology — Consumer electronics & services",
		InceptionDate: "1980-12-12", InceptionLabel: "ipo", ExpenseRatioPct: nil, DividendYieldPct: nil,
		Description:   "Apple diseña y vende iPhone, Mac, iPad, servicios (App Store, iCloud) y accesorios. AAPLx es el token xStocks respaldado 1:1 por AAPL.",
		DescriptionEn: "Apple designs and sells iPhone, Mac, iPad, services (App Store, iCloud) and accessories. AAPLx is the xStocks token backed 1:1 by AAPL.",
		SourceName:    "Nasdaq / Apple Investor Relations", SourceUrl: "https://www.nasdaq.com/market-activity/stocks/aapl", AsOf: "2026-11-27",
	},
	"NVDAx": {
		Issuer: "Backed Finance (xStocks)", UnderlyingTicker: "NVDA", UnderlyingName: "NVIDIA Corporation",
		AssetType: "stock", Exchange: "NASDAQ", Sector: "Technology — Semiconductors (GPU / AI accelerators)",
		InceptionDate: "1999-01-22", InceptionLabel: "ipo", ExpenseRatioPct: nil, DividendYieldPct: nil,
		Description:   "NVIDIA diseña GPUs y aceleradores de IA para data centers, gaming y automoción. NVDAx es el token xStocks respaldado 1:1 por NVDA.",
		DescriptionEn: "NVIDIA designs GPUs and AI accelerators for data centers, gaming and automotive. NVDAx is the xStocks token backed 1:1 by NVDA.",
		SourceName:    "Nasdaq / NVIDIA Investor Relations", SourceUrl: "https://www.nasdaq.com/market-activity/stocks/nvda", AsOf: "2026-11-27",
	},
}

func CuratedFor(symbol string) *CuratedAssetInfo { return CuratedAssetInfoBySymbol[symbol] }

func curatedJSON(c *CuratedAssetInfo) any {
	if c == nil {
		return nil
	}
	return O(
		F("issuer", c.Issuer), F("underlyingTicker", c.UnderlyingTicker), F("underlyingName", c.UnderlyingName),
		F("assetType", c.AssetType), F("exchange", c.Exchange), F("sector", c.Sector),
		F("inceptionDate", c.InceptionDate), F("inceptionLabel", c.InceptionLabel),
		F("expenseRatioPct", numPtr(c.ExpenseRatioPct)), F("dividendYieldPct", numPtr(c.DividendYieldPct)),
		F("description", c.Description), F("descriptionEn", c.DescriptionEn),
		F("sourceName", c.SourceName), F("sourceUrl", c.SourceUrl), F("asOf", c.AsOf),
	)
}

func numPtr(p *float64) any {
	if p == nil {
		return nil
	}
	return *p
}

// ---- asset-info-service.ts ----

type AssetInfoView struct {
	JSON JObj
}

var assetViewCache sync.Mutex
var assetViews = map[string]struct {
	at   int64
	view JObj
}{}

func (a *App) AssetInfoFor(token *TokenInfo, now int64) JObj {
	if now == 0 {
		now = NowMs()
	}
	assetViewCache.Lock()
	if hit, ok := assetViews[token.Symbol]; ok && now-hit.at < 60000 {
		v := hit.view
		assetViewCache.Unlock()
		return v
	}
	assetViewCache.Unlock()

	curated := CuratedFor(token.Symbol)
	detail := a.up.JupiterPriceDetail(token.Mint)
	meta := a.up.JupiterTokenMeta(token.Mint)

	var priceChange any
	if detail.PriceChange24hPct != nil {
		priceChange = *detail.PriceChange24hPct
	} else if meta != nil && meta.PriceChange24hPct != nil {
		priceChange = *meta.PriceChange24hPct
	}
	standard := any(nil)
	if meta != nil {
		for _, tg := range meta.Tags {
			if tg == "token-2022" {
				standard = "Token-2022"
			}
		}
	}
	tags := []string{}
	if meta != nil && meta.Tags != nil {
		tags = meta.Tags
	}
	program := any(nil)
	if meta != nil && meta.HasProgram {
		program = meta.TokenProgram
	}
	view := O(
		F("symbol", token.Symbol), F("name", token.Name), F("human", token.Human),
		F("mint", token.Mint), F("decimals", float64(token.Decimals)),
		F("mode", "paper"), F("eligible", true), F("eligibility", eligibilityJSON()),
		F("live", O(
			F("priceUsd", numPtr(detail.USDPrice)),
			F("priceChange24hPct", priceChange),
			F("volume24hUsd", metaNum(meta, func(m *JupiterTokenMeta) *float64 { return m.Volume24hUSD })),
			F("underlyingMarketCapUsd", numPtr(detail.UnderlyingMarketCapUSD)),
			F("tokenMarketCapUsd", metaNum(meta, func(m *JupiterTokenMeta) *float64 { return m.TokenMarketCapUSD })),
			F("holderCount", metaNum(meta, func(m *JupiterTokenMeta) *float64 { return m.HolderCount })),
			F("circulatingSupply", metaNum(meta, func(m *JupiterTokenMeta) *float64 { return m.CirculatingSupply })),
			F("icon", metaStr(meta, func(m *JupiterTokenMeta) (string, bool) { return m.Icon, m.HasIcon })),
			F("isVerified", metaBool(meta)),
			F("tags", tags),
			F("source", "jupiter"),
			F("asOf", isoMs(now)),
		)),
		F("curated", curatedJSON(curated)),
		F("token", O(
			F("standard", standard),
			F("program", program),
			F("network", "Solana mainnet"),
			F("backing", "xStocks: cada token está respaldado 1:1 por el subyacente, custodiado por Backed Finance."),
			F("backingEn", "xStocks: each token is backed 1:1 by the underlying, custodied by Backed Finance."),
		)),
	)
	if detail.USDPrice != nil && meta != nil {
		assetViewCache.Lock()
		assetViews[token.Symbol] = struct {
			at   int64
			view JObj
		}{at: now, view: view}
		assetViewCache.Unlock()
	}
	return view
}

func metaNum(m *JupiterTokenMeta, get func(*JupiterTokenMeta) *float64) any {
	if m == nil {
		return nil
	}
	if p := get(m); p != nil {
		return *p
	}
	return nil
}

func metaStr(m *JupiterTokenMeta, get func(*JupiterTokenMeta) (string, bool)) any {
	if m == nil {
		return nil
	}
	if s, ok := get(m); ok {
		return s
	}
	return nil
}

func metaBool(m *JupiterTokenMeta) any {
	if m == nil {
		return nil
	}
	return m.IsVerified
}

func (a *App) AllAssetInfo() []JObj {
	out := make([]JObj, 0, len(Registry))
	for i := range Registry {
		out = append(out, a.AssetInfoFor(&Registry[i], 0))
	}
	return out
}
