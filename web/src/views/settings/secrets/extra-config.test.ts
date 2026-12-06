import { describe, expect, it } from "vitest";
import { extraConfigError } from "./extra-config";

describe("非交易所密钥的额外配置校验", () => {
  it("留空或 JSON 对象合法", () => {
    expect(extraConfigError("")).toBe("");
    expect(extraConfigError("  ")).toBe("");
    expect(extraConfigError('{"region":"ap-guangzhou"}')).toBe("");
  });

  it("不是 JSON 或不是对象时给出提示", () => {
    expect(extraConfigError("not json")).toContain("不是有效的 JSON");
    for (const text of ["[]", '"text"', "42", "null"]) {
      expect(extraConfigError(text)).toContain("必须是 JSON 对象");
    }
  });
});
