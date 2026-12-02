package onda

import (
	"net/http"
)

// catalog.go is the versioned asset catalog E4 introduces. The version is
// compiled into the binary and republished in every quote and every catalog
// response, so a catalog that changes without changing the version fails the
// catalog test instead of drifting silently.

// AssetCatalogVersion identifies the content of the catalog below. Bump it in
// the same change that edits CatalogItems.
const AssetCatalogVersion = "2026-12-01.1"

// CatalogItem is one tradable asset of the catalog.
type CatalogItem struct {
	Mint     string
	Symbol   string
	Decimals int
	Tradable bool
	Sellable bool
	Source   string
}

// CatalogItems is the closed list of mints this build accepts. Native SOL and
// USDC carry the catalog; the xStock registry entries are added from Registry so
// there is one place that names them.
func CatalogItems() []CatalogItem {
	items := []CatalogItem{
		{Mint: solMint, Symbol: "SOL", Decimals: solDecimals, Tradable: true, Sellable: true, Source: "native"},
		{Mint: USDC.Mint, Symbol: "USDC", Decimals: USDC.Decimals, Tradable: true, Sellable: true, Source: "spl"},
	}
	for _, token := range Registry {
		items = append(items, CatalogItem{
			Mint: token.Mint, Symbol: token.Symbol, Decimals: token.Decimals,
			Tradable: true, Sellable: true, Source: "spl",
		})
	}
	return items
}

// catalogItem resolves a mint or a symbol. A symbol only resolves through this
// list, never through a live search, so a spoofed symbol cannot enter.
func catalogItem(raw string) (CatalogItem, bool) {
	for _, item := range CatalogItems() {
		if raw == item.Mint || raw == item.Symbol {
			return item, true
		}
	}
	return CatalogItem{}, false
}

// catalogForNetwork keeps the USDC entry honest: the mint of the configured
// cluster is the one the server actually accepts, so the catalog publishes it
// instead of the mainnet address.
func (a *App) catalogForNetwork() []CatalogItem {
	items := CatalogItems()
	for i := range items {
		if items[i].Symbol == "USDC" {
			items[i].Mint = a.chain().usdcMint()
		}
	}
	return items
}

func (a *App) catalogJSON() JObj {
	items := []any{}
	for _, item := range a.catalogForNetwork() {
		items = append(items, O(
			F("mint", item.Mint), F("symbol", item.Symbol), F("decimals", item.Decimals),
			F("tradable", item.Tradable), F("sellable", item.Sellable), F("source", item.Source),
		))
	}
	usdc := a.chain().usdcMint()
	pairs := []any{
		O(F("inMint", usdc), F("outMint", solMint), F("minUsd", 1), F("maxUsd", a.cfg.dailyLimit())),
		O(F("inMint", solMint), F("outMint", usdc), F("minUsd", 1), F("maxUsd", a.cfg.dailyLimit())),
	}
	return O(
		F("catalogVersion", AssetCatalogVersion),
		F("network", a.chain().network()),
		F("items", items),
		F("pairs", pairs),
	)
}

func (a *App) handleCatalog(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("cache-control", "no-store")
	writeJSON(w, 200, a.catalogJSON())
}

// handleQuotesCatalog publishes the pair list a client needs before quoting.
func (a *App) handleCatalogPairs(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("cache-control", "no-store")
	pairs := []any{}
	items := a.catalogForNetwork()
	for _, in := range items {
		for _, out := range items {
			if in.Mint == out.Mint || !in.Tradable || !out.Tradable {
				continue
			}
			pairs = append(pairs, O(F("inMint", in.Mint), F("outMint", out.Mint),
				F("minUsd", 1), F("maxUsd", a.cfg.dailyLimit())))
		}
	}
	writeJSON(w, 200, O(F("catalogVersion", AssetCatalogVersion), F("network", a.chain().network()), F("pairs", pairs)))
}

// seedCatalog stores the catalog of this build under its version. It runs at
// boot so a deployment can answer "what did version X contain" from the
// database, and it never touches rows of another version.
func (a *App) seedCatalog() {
	for _, item := range a.catalogForNetwork() {
		a.db.Run("INSERT INTO asset_catalog(version,mint,symbol,decimals,tradable,sellable,source) VALUES(?,?,?,?,?,?,?) ON CONFLICT(version,mint) DO NOTHING",
			AssetCatalogVersion, item.Mint, item.Symbol, item.Decimals, item.Tradable, item.Sellable, item.Source)
	}
}
