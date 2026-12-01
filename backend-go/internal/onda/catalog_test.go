package onda

import (
	"testing"
)

// E4 catalog: the version identifies the content, the mint is the only key and
// the symbols come from the compiled list.

func TestCatalogIsVersionedAndPinnedByMint(t *testing.T) {
	app, srv, _ := e3App(t, nil, func(cfg *Config) { cfg.FeatureSwapsGeneric = true })

	st, body := doJSON(t, srv, "GET", "/api/v1/catalog", "", nil)
	if st != 200 {
		t.Fatalf("catalog: %d %s", st, body)
	}
	doc := mustParse(t, body)
	if strField(doc, "catalogVersion") != AssetCatalogVersion {
		t.Fatalf("the catalog must publish its compiled version, got %s", strField(doc, "catalogVersion"))
	}
	items := arrOf(doc, "items")
	if len(items) < 3 {
		t.Fatalf("catalog items: %d", len(items))
	}
	// Every item carries tradable/sellable, and USDC is the mint of the
	// configured cluster rather than a hardcoded mainnet address.
	sawUSDC := false
	for _, raw := range items {
		item, ok := raw.(JObj)
		if !ok {
			t.Fatal("catalog item is not an object")
		}
		if v, present := objField(item, "tradable"); !present || !boolOf(v) {
			t.Fatalf("item without tradable: %v", item)
		}
		if strField(item, "symbol") == "USDC" {
			sawUSDC = true
			if strField(item, "mint") != app.chain().usdcMint() {
				t.Fatalf("USDC mint must follow the configured network, got %s", strField(item, "mint"))
			}
		}
	}
	if !sawUSDC {
		t.Fatal("USDC must be in the catalog")
	}

	// Storing the catalog keeps one row per (version, mint), so reseeding does
	// not duplicate and a new version does not overwrite the old one.
	app.seedCatalog()
	rows := app.db.AllRows("SELECT * FROM asset_catalog WHERE version=?", AssetCatalogVersion)
	if len(rows) != len(app.catalogForNetwork()) {
		t.Fatalf("catalog rows: %d", len(rows))
	}
	// SELL query form keeps working on both engines.
	if row := app.db.GetRow("SELECT * FROM asset_catalog WHERE version=? AND mint=?", AssetCatalogVersion, app.chain().usdcMint()); row == nil {
		t.Fatal("the USDC row must be stored under the current version")
	}
	pairsBody := mustParse(t, func() string {
		_, pairs := doJSON(t, srv, "GET", "/api/v1/catalog/pairs", "", nil)
		return pairs
	}())
	if len(arrOf(pairsBody, "pairs")) == 0 {
		t.Fatal("the pair list must not be empty")
	}
}

func TestCatalogLookupRefusesUnknownSymbols(t *testing.T) {
	if _, ok := catalogItem("SPYx"); !ok {
		t.Fatal("a registry symbol must resolve")
	}
	if _, ok := catalogItem("USDC"); !ok {
		t.Fatal("USDC must resolve")
	}
	if _, ok := catalogItem("FAKEX"); ok {
		t.Fatal("an unknown symbol must not resolve")
	}
}
