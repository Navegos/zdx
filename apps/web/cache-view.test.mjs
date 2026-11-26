import { expect, test } from "bun:test";
import {
  cacheRequests,
  FLAG_INFO,
  flagRows,
  gap,
  hitState,
  percent,
  READ_UNKNOWN_TEXT,
  tokens,
  usd,
  withheldInputsText,
  worstFlag,
} from "./src/lib/cacheView.ts";

const model = (key, flags, extra = {}) => ({
  key,
  kind: "model",
  provider: extra.provider ?? "provider-a",
  model: extra.model ?? "model-a",
  cache: { flags, causes: [], read_shortfall_tokens: extra.shortfall },
  cost: extra.shortfallUsd === undefined ? undefined : { shortfall_usd: extra.shortfallUsd },
});
const tool = (key) => ({ key, kind: "tool" });

const trajectory = {
  turns: [
    { index: 1, spans: [{ key: "input:0", kind: "input" }, model("m1", ["cold_start"]), tool("t1"), model("m2", [])] },
    {
      index: 2,
      spans: [
        { key: "m-legacy", kind: "model" },
        model("m3", ["cache_lost"], { shortfall: 5_000, shortfallUsd: 0.01 }),
        model("m4", ["write_spike"]),
        model("m5", ["miss_after_idle"], { shortfall: 40_000, shortfallUsd: 0.12 }),
      ],
    },
    {
      index: 3,
      spans: [
        model("m6", ["no_cache_data"], { model: "model-b" }),
        model("m7", ["no_cache_data"], { model: "model-b" }),
        model("m8", ["cache_lost"], { shortfall: 9_000, shortfallUsd: 0.03 }),
      ],
    },
  ],
};

test("requests keep thread order, turn numbers, and Timeline numbering", () => {
  const requests = cacheRequests(trajectory);
  expect(requests.map((r) => r.span.key)).toEqual(["m1", "m2", "m3", "m4", "m5", "m6", "m7", "m8"]);
  expect(requests.map((r) => r.number)).toEqual([1, 2, 2, 3, 4, 1, 2, 3]);
  expect(requests.filter((r) => r.newTurn).map((r) => r.span.key)).toEqual(["m1", "m6"]);
});

test("flag rows rank by severity, then shortfall cost, and fold no-data per model", () => {
  const rows = flagRows(cacheRequests(trajectory));
  expect(rows.map((r) => [r.request.span.key, r.flag, r.count])).toEqual([
    ["m8", "cache_lost", 1],
    ["m3", "cache_lost", 1],
    ["m5", "miss_after_idle", 1],
    ["m4", "write_spike", 1],
    ["m1", "cold_start", 1],
    ["m6", "no_cache_data", 2],
  ]);
});

test("unknown cache reads fold per model, apart from no-data rows", () => {
  const unknown = (key, name) => ({
    ...model(key, ["read_unknown"], { model: name }),
    cache: { flags: ["read_unknown"], causes: [], data: "not_reported", read_unknown: "omitted" },
  });
  const rows = flagRows(
    cacheRequests({
      turns: [
        {
          index: 1,
          spans: [
            unknown("u1", "model-g"),
            unknown("u2", "model-g"),
            model("n1", ["no_cache_data"], { model: "model-g" }),
            unknown("u3", "model-h"),
            model("c1", ["cold_start"], { model: "model-g" }),
          ],
        },
      ],
    }),
  );
  expect(rows.map((r) => [r.request.span.key, r.flag, r.count])).toEqual([
    ["c1", "cold_start", 1],
    ["u1", "read_unknown", 2],
    ["u3", "read_unknown", 1],
    ["n1", "no_cache_data", 1],
  ]);
  expect(FLAG_INFO.read_unknown.tone).toBe("muted");
  expect(READ_UNKNOWN_TEXT.omitted).toContain("did not include");
  expect(READ_UNKNOWN_TEXT.not_recorded).toContain("may not be a real 0");
  expect(hitState({ data: "not_reported", read_unknown: "omitted" })).toBe("unreported");
});

test("worst flag picks the most serious one", () => {
  expect(worstFlag(["cold_start", "write_spike"])).toBe("write_spike");
  expect(worstFlag(["read_unknown", "cold_start"])).toBe("cold_start");
  expect(worstFlag([])).toBeUndefined();
});

test("formatting keeps unknown values unknown", () => {
  expect(percent(undefined)).toBe("—");
  expect(percent(0)).toBe("0%");
  expect(percent(0.004)).toBe("<1%");
  expect(percent(0.9951)).toBe(">99%");
  expect(percent(1)).toBe("100%");
  expect(tokens(950)).toBe("950");
  expect(tokens(38_400)).toBe("38k");
  expect(tokens(2_925_662)).toBe("2.9M");
  expect(usd(0)).toBe("$0");
  expect(usd(0.004)).toBe("<$0.01");
  expect(usd(1.234)).toBe("$1.23");
  expect(gap(undefined)).toBe("—");
  expect(gap(396_000)).toBe("6m 36s");
  expect(gap(227_844_140)).toBe("2d 15h");
});

test("hit state tells an unreported route from an empty prompt", () => {
  expect(hitState(undefined)).toBe("unreported");
  expect(hitState({ data: "not_reported" })).toBe("unreported");
  expect(hitState({ data: "reported" })).toBe("empty");
  expect(hitState({ data: "observed", hit_ratio: 0 })).toBe("known");
});

test("withheld inputs keep an absent report apart from an empty one", () => {
  expect(withheldInputsText(undefined)).toBeUndefined();
  expect(withheldInputsText({})).toBe("Provider withheld no reasoning");
  expect(withheldInputsText({ removed_reasoning: { prefix_mismatch: 2, turn_boundary: 3 }, unrecognized: 1 })).toBe(
    "Provider withheld reasoning: 3 turn boundary, 2 prefix mismatch · 1 unrecognized input change(s)",
  );
  expect(withheldInputsText({ unrecognized: 2 })).toBe("Provider withheld no reasoning · 2 unrecognized input change(s)");
});
