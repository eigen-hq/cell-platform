// The price list of the release (E-177) offers a price for a model the admin
// has not priced; a price the admin set is never replaced.
export type Listed = { input: number; output: number };
type PriceList = Record<string, Record<string, Listed>>;

// listed is the list price of a model of a provider: its own, or that of the
// name without the date of its version (as the API counts it).
export function listed(list: PriceList | undefined, provider: string | undefined, model: string): Listed | undefined {
  const of = list?.[provider ?? ""];
  if (!of) return undefined;
  const base = /^(.+)-(\d{4}-\d{2}-\d{2}|\d{8})$/.exec(model)?.[1];
  const p = of[model] ?? (base ? of[base] : undefined);
  return p && { input: p.input, output: p.output };
}

// prefill fills the empty prices of the form from the list and returns the
// models it filled. The list is in US dollars: other currencies get none.
export function prefill(
  prices: Record<string, { input: number | null; output: number | null }>,
  currency: string,
  list: PriceList | undefined,
  provider: string | undefined,
): string[] {
  if (currency.trim().toUpperCase() !== "USD") return [];
  const filled: string[] = [];
  for (const [m, p] of Object.entries(prices)) {
    if (p.input != null || p.output != null) continue;
    const l = listed(list, provider, m);
    if (!l) continue;
    p.input = l.input;
    p.output = l.output;
    filled.push(m);
  }
  return filled;
}
