import { readdirSync, readFileSync } from "node:fs";
import { expect, test } from "vitest";

test("the backend and MCP hold no Privy signer or secret", () => {
  const roots = ["../src/", "../../../agent/"];
  const offenders: string[] = [];
  const walk = (url: URL) => {
    for (const entry of readdirSync(url, { withFileTypes: true })) {
      if (entry.name === "node_modules" || entry.name === "dist") continue;
      const child = new URL(entry.name + (entry.isDirectory() ? "/" : ""), url);
      if (entry.isDirectory()) walk(child);
      else if (/\.(ts|js|mjs|json)$/.test(entry.name) && /privy/i.test(readFileSync(child, "utf8"))) offenders.push(child.pathname);
    }
  };
  for (const r of roots) walk(new URL(r, import.meta.url));
  expect(offenders).toEqual([]);
});
