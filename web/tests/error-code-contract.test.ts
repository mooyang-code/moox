// @vitest-environment node
import { readFileSync } from "node:fs";
import { resolve } from "node:path";
import { describe, expect, it } from "vitest";
import { ErrorCode } from "@/api/ret-info";

const PROTO_PATH = resolve(__dirname, "../../packages/commonpb/moox_common.proto");

function stripProtoComments(source: string): string {
  return source.replace(/\/\*[\s\S]*?\*\//g, "").replace(/\/\/[^\n]*/g, "");
}

function parseProtoEnum(protoSource: string, enumName: string): Record<string, number> {
  const cleaned = stripProtoComments(protoSource);
  const headerRe = new RegExp(`\\benum\\s+${enumName}\\s*\\{`);
  const match = headerRe.exec(cleaned);
  if (!match) {
    throw new Error(`未在 proto 中找到 enum ${enumName}`);
  }

  let depth = 1;
  let idx = match.index + match[0].length;
  const bodyStart = idx;
  while (idx < cleaned.length && depth > 0) {
    const ch = cleaned[idx];
    if (ch === "{") depth += 1;
    else if (ch === "}") depth -= 1;
    idx += 1;
  }
  if (depth !== 0) {
    throw new Error(`enum ${enumName} 缺少闭合花括号`);
  }

  const body = cleaned.slice(bodyStart, idx - 1);
  const entries: Record<string, number> = {};
  for (const rawStmt of body.split(";")) {
    const stmt = rawStmt.trim();
    if (!stmt || stmt.startsWith("option ")) continue;
    const entryMatch = /^([A-Z][A-Z0-9_]*)\s*=\s*(-?\d+)(?:\s*\[[\s\S]*\])?$/.exec(stmt);
    if (!entryMatch) {
      throw new Error(`无法解析 enum ${enumName} 条目：${stmt}`);
    }
    const [, name, rawValue] = entryMatch;
    if (Object.prototype.hasOwnProperty.call(entries, name)) {
      throw new Error(`enum ${enumName} 存在重复成员：${name}`);
    }
    entries[name] = Number(rawValue);
  }
  return entries;
}

describe("frontend ErrorCode contract", () => {
  it("web/src/api/ret-info.ts 的 ErrorCode 集合与数值与 packages/commonpb/moox_common.proto 完全一致", () => {
    const protoSource = readFileSync(PROTO_PATH, "utf8");
    const protoErrorCodes = parseProtoEnum(protoSource, "ErrorCode");

    const protoKeys = Object.keys(protoErrorCodes).sort();
    const webKeys = Object.keys(ErrorCode).sort();

    expect(protoKeys.length).toBeGreaterThan(0);
    expect(webKeys).toEqual(protoKeys);
    expect(ErrorCode).toEqual(protoErrorCodes);
  });

  it("proto 枚举解析器能过滤注释、区分同名文件内其他枚举并对缺失或非法条目报错", () => {
    const sample = `
      syntax = "proto3";
      enum TotalMode {
        AUTO = 0;
      }
      // ErrorCode 说明
      enum ErrorCode {
        /* 块注释中的 FAKE = 99; 不应被解析 */
        SUCCESS = 0;
        // 行注释中的 IGNORED = 88;
        INVALID_PARAM = 1;
        CONFLICT = 14 [custom_opt = "x"];
      }
    `;
    expect(parseProtoEnum(sample, "ErrorCode")).toEqual({
      SUCCESS: 0,
      INVALID_PARAM: 1,
      CONFLICT: 14
    });

    expect(() => parseProtoEnum(sample, "MissingEnum")).toThrow(/MissingEnum/);
    expect(() => parseProtoEnum("enum ErrorCode { BAD_LINE = abc; }", "ErrorCode")).toThrow(/无法解析/);
  });
});
