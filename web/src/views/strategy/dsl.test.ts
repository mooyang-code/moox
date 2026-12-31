import { describe, expect, it } from "vitest";
import {
  classifyWideSignalDSL,
  extractDiagnosticLine,
  isWideSignalDSL,
  mixedMarketTemplate,
  pairTemplate,
  describeRuleType,
  parseDSL,
  poolTemplate,
  rankedTemplate,
  summarizeDSL,
  timingTemplate,
  tunedTemplate
} from "./dsl";

describe("strategy DSL preview", () => {
  it("parses the v3 templates into read-only summaries without syntax errors", () => {
    const ranked = parseDSL(rankedTemplate);
    expect(ranked.syntaxError).toBe("");
    expect(ranked.preview).toMatchObject({ name: "binance_spot_momentum", bar: "1m", leverage: "1" });
    expect(ranked.preview?.rules).toEqual([
      { id: "long_momentum", name: "多头动量选币", type: "rank" },
      { id: "btc_trend", name: "BTC 上穿均线", type: "rank", timing: true }
    ]);
    expect(ranked.preview?.universe).toContain("排除 BTC-USDT");

    const aged = parseDSL(
      "name: a\nuniverse: {min_age_bars: 5}\nrules:\n  - {id: f, type: rank, allow_empty: true, universe: {max_age_bars: 30, age_markets: all}}\n"
    );
    expect(aged.preview?.universe).toBe("上市满 5 根；规则 f：上市不满 30 根，年龄按全部市场判断（允许为空）");

    const excluded = parseDSL("name: e\nrules:\n  - {id: g, type: rank, universe: {exclude_tags: [meme, new]}}\n");
    expect(excluded.preview?.universe).toBe("全部标的；规则 g：排除标签 meme、new");

    const timing = parseDSL(timingTemplate);
    expect(timing.syntaxError).toBe("");
    expect(timing.preview?.rules).toEqual([{ id: "majors_trend", name: "主流币均线择时", type: "rank", timing: true }]);
    expect(timingTemplate).toContain("bars[-1].bias");
  });

  it("extracts rule-level markets and ignores unknown market labels in preview", () => {
    const mixed = parseDSL(
      "name: m\nmarket: {select: both, prefer: spot}\nrules:\n  - {id: a, type: rank, market: swap}\n  - {id: b, type: rank}\n"
    );
    expect(mixed.syntaxError).toBe("");
    expect(mixed.preview?.rules.map(rule => rule.market)).toEqual(["swap", undefined]);
    expect(summarizeDSL("name: m\nrules:\n  - {id: a, type: rank, market: spot}\n")).toContain("a（rank，现货）");
    expect(parseDSL("name: m\nrules:\n  - {id: a, type: rank, market: both}\n").preview?.rules[0].market).toBeUndefined();
  });

  it("summarizes a definition in one line and reports YAML syntax failures with line numbers", () => {
    expect(summarizeDSL(rankedTemplate)).toContain("2 条规则");
    expect(summarizeDSL("name: off\nbar: 1h@15m\nrules:\n  - {id: a, type: rank}\n")).toContain("1h（偏移 15m） · 1 条规则");
    expect(summarizeDSL("name: [")).toBe("DSL 无法解析");
    expect(summarizeDSL("name: a")).toBe("DSL 没有规则");

    const broken = parseDSL("name: ok\nrules: [\n");
    expect(broken.preview).toBeNull();
    expect(broken.syntaxError).not.toBe("");
    expect(broken.syntaxErrorLine).toBeGreaterThan(0);

    const aliasBroken = parseDSL("name: test\nrules: *missing\n");
    expect(aliasBroken.preview).toBeNull();
    expect(aliasBroken.syntaxError).not.toBe("");
  });

  it("extracts 1-based YAML line numbers from ValidateStrategy diagnostics and ignores expression-local lines", () => {
    expect(extractDiagnosticLine(["策略 DSL 不是合法的 YAML（第 12 行附近）：缺少冒号"])).toBe(12);
    expect(extractDiagnosticLine(["yaml: line 9: mapping values are not allowed"])).toBe(9);
    expect(extractDiagnosticLine(["语法错误（第 1 行第 21 列）：表达式写法不合法"])).toBe(0);
    expect(extractDiagnosticLine(["rules[0] 缺少 id"])).toBe(0);
  });
});

describe("tuned and mixed-market templates", () => {
  it("parses tuned template and marks tuned flag", () => {
    const tuned = parseDSL(tunedTemplate);
    expect(tuned.syntaxError).toBe("");
    expect(tuned.preview?.tuned).toBe(true);
    expect(tuned.preview?.rules.map(rule => rule.id)).toEqual(["above_ma"]);
    expect(tunedTemplate).not.toContain("factors:");
    expect(tunedTemplate).toContain("factor_params:");
    expect(tunedTemplate).toContain("ma__var:");
    expect(tunedTemplate).toContain('params("ma__var", "window")');
  });

  it("describes market modes accurately", () => {
    expect(parseDSL(rankedTemplate).preview?.market).toBe("按计算任务的市场");
    expect(parseDSL("name: a\nmarket: {select: spot}\nrules:\n  - {id: r, type: rank}\n").preview?.market).toBe("选币范围 现货");
    expect(parseDSL(mixedMarketTemplate).preview?.market).toBe("选币范围 现货与永续，优先在永续下单");
    expect(mixedMarketTemplate).toContain("side: short");
    expect(mixedMarketTemplate).not.toContain("factor_params:");
  });
});

describe("策略池预览", () => {
  const head = "name: p\nbar: 1h\n";
  const members = "strategy_pool:\n  members:\n    - {id: a, strategy: s_a}\n    - {id: b, strategy: s_b}\n";
  const fixed = `${head}${members}  allocation: {method: fixed, ratios: {a: 0.6, b: 0.4}}\nportfolio: {leverage: 1}\n`;
  const drift = `${head}${members}  allocation:\n    method: drift\n    ratios: {a: 0.6, b: 0.4}\n`;

  it("解析策略池模板并生成只读摘要", () => {
    const result = parseDSL(poolTemplate);
    expect(result.syntaxError).toBe("");
    expect(result.preview?.rules).toEqual([]);
    expect(result.preview?.market).toBe("成员市场的并集（各成员按自己的 market）");
    expect(result.preview?.pool).toEqual({
      memberIds: ["a", "b"],
      method: "rotation",
      top: 1,
      timingWindow: 24,
      step: "0.2"
    });
    expect(summarizeDSL(poolTemplate)).toBe("1h · 策略池：2 个成员，轮动（前 1 名），择时 24 根，步长 0.2");
  });

  it("生成固定比例与漂移分配的摘要", () => {
    expect(summarizeDSL(fixed)).toBe("1h · 策略池：2 个成员，固定比例");
    const driftRich = `${drift}    start: "2026-01-17T07:00:00Z"\n    sides: {long: {rebalance: every_bar}}\n    switch:\n      - when: {empty: b}\n        move: {from: a, to: [b]}\n  exposure: {bands: [{min: 0, max: 0.3, adjust: auto, pivot: 1}]}\n  gross: {min: 1, max: 1.5}\n  freeze: {watch: long, window_bars: 1, threshold: 0.1, bars: 4}\n`;
    expect(parseDSL(driftRich).preview?.pool).toMatchObject({ method: "drift", driftStart: "2026-01-17T07:00:00Z" });
    expect(summarizeDSL(driftRich)).toBe(
      "1h · 策略池：2 个成员，漂移分配（起点 2026-01-17T07:00:00Z），条件转移，净敞口区间，总杠杆区间，波动冻结"
    );
    const initial = `${drift}    initial: {at: "2026-01-17", ratios: {a: 0.5, b: 0.5}}\n`;
    expect(summarizeDSL(initial)).toBe("1h · 策略池：2 个成员，漂移分配（起点 2026-01-17）");
    expect(summarizeDSL(drift)).toBe("1h · 策略池：2 个成员，漂移分配");
    const invVol = `${head}${members}  allocation:\n    method: inv_vol\n    inv_vol: {window: 168, total: 1.0, vol_floor: 0.001, cap: 0.5}\n  timing: {window: 72}\n  step: 0.1\n`;
    expect(parseDSL(invVol).preview?.pool).toEqual({
      memberIds: ["a", "b"],
      method: "inv_vol",
      top: 0,
      invVolWindow: 168,
      timingWindow: 72,
      step: "0.1"
    });
    expect(summarizeDSL(invVol)).toBe("1h · 策略池：2 个成员，逆波动率（窗口 168 根），择时 72 根，步长 0.1");
  });
});

describe("pair template", () => {
  it("parses as a pair rule and names the rule type", () => {
    const parsed = parseDSL(pairTemplate);
    expect(parsed.syntaxError).toBe("");
    expect(parsed.preview?.rules).toEqual([{ id: "carry", name: "资金费套利", type: "pair" }]);
    expect(parsed.preview?.market).toBe("多腿现货、空腿永续");
    const listed = parseDSL(
      "name: p\nmarket: {select: swap}\nrules:\n  - {id: c, type: pair, pairs: [{id: a, long: A, short: B}], score: '1', weight: 1}\n"
    );
    expect(listed.preview).toMatchObject({ market: "两条腿都在永续", universe: "配对列表（1 对）" });
    const aged = parseDSL(
      "name: p\nmarket: {select: spot}\nuniverse: {min_age_bars: 240}\nrules:\n  - {id: c, type: pair, pairs: [{id: a, long: A, short: B}], score: '1', weight: 1}\n"
    );
    expect(aged.preview?.universe).toBe("配对列表（1 对）；上市满 240 根");
    expect(aged.preview?.market).toContain("配对只能写");
    expect(describeRuleType({ type: "pair" })).toBe("配对");
    expect(describeRuleType({ type: "rank", timing: true })).toBe("固定标的择时");
  });
});

describe("isWideSignalDSL", () => {
  const ids = (n: number) => Array.from({ length: n }, (_, i) => `S${i + 1}`);

  it("识别全市场比例 select 或候选超过 50 个标的的 signal 策略", () => {
    expect(
      isWideSignalDSL(`name: s
rules:
  - id: long_r
    score: alpha
    select: { top: 0.5 }
    weight: { total: 0.5, method: signal }
  - id: short_r
    side: short
    score: alpha
    select: { bottom: 0.5 }
    weight: { total: 0.5, method: signal }
`)
    ).toBe(true);
    expect(
      isWideSignalDSL(`name: s
rules:
  - id: long_r
    score: alpha
    select: { top: 30 }
    weight: { total: 0.5, method: signal }
  - id: short_r
    side: short
    score: alpha
    select: { bottom: 30 }
    weight: { total: 0.5, method: signal }
`)
    ).toBe(true);
    expect(
      isWideSignalDSL(`name: s
rules:
  - id: r
    score: alpha
    select: { range: [1, 51] }
    weight: { total: 1, method: signal }
`)
    ).toBe(true);
    expect(
      isWideSignalDSL(`name: s
universe:
  include: [${ids(60).join(", ")}]
rules:
  - id: long_r
    score: alpha
    select: { top: 0.5 }
    weight: { total: 0.5, method: signal }
  - id: short_r
    side: short
    score: alpha
    select: { bottom: 0.5 }
    weight: { total: 0.5, method: signal }
`)
    ).toBe(true);
  });

  it("非 signal、候选不超过 50 个标的或有限小池返回 false", () => {
    expect(
      isWideSignalDSL(`name: s
rules:
  - id: r
    score: alpha
    select: { top: 10000 }
    weight: { total: 1, method: equal }
`)
    ).toBe(false);
    expect(
      isWideSignalDSL(`name: s
rules:
  - id: long_r
    score: alpha
    select: { top: 25 }
    weight: { total: 0.5, method: signal }
  - id: short_r
    side: short
    score: alpha
    select: { bottom: 25 }
    weight: { total: 0.5, method: signal }
`)
    ).toBe(false);
    expect(
      isWideSignalDSL(`name: s
universe:
  include: [${ids(40).join(", ")}]
rules:
  - id: long_r
    score: alpha
    select: { top: 10000 }
    weight: { total: 0.5, method: signal }
  - id: short_r
    side: short
    score: alpha
    select: { bottom: 10000 }
    weight: { total: 0.5, method: signal }
`)
    ).toBe(false);
    expect(
      isWideSignalDSL(`name: s
rules:
  - id: r
    pool: [BTC-USDT, ETH-USDT, SOL-USDT]
    score: alpha
    select: { top: 0.5 }
    weight: { total: 1, method: signal }
`)
    ).toBe(false);
    expect(isWideSignalDSL("")).toBe(false);
    expect(isWideSignalDSL(poolTemplate)).toBe(false);
  });

  it("规则级 universe 逐字段覆盖语义与后端 Strategy.RuleUniverse 一致", () => {
    // 1. 策略级 tags + 规则级 include（未覆写 tags）：白名单为 tags 成员 ∪ include，无固定上限 -> wide
    expect(
      isWideSignalDSL(`name: s
universe:
  tags: [all_swap]
rules:
  - id: r
    universe: { include: [A, B, C] }
    score: alpha
    select: { top: 10000 }
    weight: { total: 1, method: signal }
`)
    ).toBe(true);
    expect(
      isWideSignalDSL(`name: s
universe:
  tags: [all_swap]
rules:
  - id: r
    universe: { include: [A, B, C] }
    score: alpha
    select: { top: 0.5 }
    weight: { total: 1, method: signal }
`)
    ).toBe(true);

    // 2. 策略级 include(60) + exclude(20)，规则级 exclude(1) 覆盖而非叠加 -> 59 > 50 -> wide
    expect(
      isWideSignalDSL(`name: s
universe:
  include: [${ids(60).join(", ")}]
  exclude: [${ids(20).join(", ")}]
rules:
  - id: r
    universe: { exclude: [S1] }
    score: alpha
    select: { top: 10000 }
    weight: { total: 1, method: signal }
`)
    ).toBe(true);

    // 3. 策略级 include(60) + exclude(20)，规则级 exclude: [] 显式清空 -> 60 > 50 -> wide
    expect(
      isWideSignalDSL(`name: s
universe:
  include: [${ids(60).join(", ")}]
  exclude: [${ids(20).join(", ")}]
rules:
  - id: r
    universe: { exclude: [] }
    score: alpha
    select: { top: 10000 }
    weight: { total: 1, method: signal }
`)
    ).toBe(true);

    // 4. 策略级 tags + include(40)，规则级 tags: [] 显式清空 tags 沿用 include(40) -> 40 <= 50 -> narrow
    expect(
      isWideSignalDSL(`name: s
universe:
  tags: [layer1]
  include: [${ids(40).join(", ")}]
rules:
  - id: r
    universe: { tags: [] }
    score: alpha
    select: { top: 10000 }
    weight: { total: 1, method: signal }
`)
    ).toBe(false);

    // 5. 策略级 include(40)，规则级 include: [] 清空白名单回到全市场 -> wide
    expect(
      isWideSignalDSL(`name: s
universe:
  include: [${ids(40).join(", ")}]
rules:
  - id: r
    universe: { include: [] }
    score: alpha
    select: { top: 10000 }
    weight: { total: 1, method: signal }
`)
    ).toBe(true);

    // 6. classifyWideSignalDSL 区分非法 YAML 中间态
    expect(classifyWideSignalDSL("name: s\nportfolio: {")).toBe("invalid");
    expect(classifyWideSignalDSL("")).toBe("narrow");
  });
});
