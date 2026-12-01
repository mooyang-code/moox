// @vitest-environment node
import { existsSync, readFileSync, readdirSync, statSync } from "node:fs";
import { dirname, relative, resolve } from "node:path";
import ts from "typescript";
import { describe, expect, it } from "vitest";
import { parse } from "yaml";

const WEB_ROOT = resolve(__dirname, "..");
const SRC_ROOT = resolve(WEB_ROOT, "src");
const HTTP_MODULE_PATH = resolve(SRC_ROOT, "api/http.ts");
const CATALOG_PATH = resolve(WEB_ROOT, "../packages/servicecatalog/catalog.yaml");

interface RawCatalogMethod {
  name?: string;
  operators?: string[];
}

interface RawCatalogService {
  path?: string;
  console_name?: string;
  methods?: RawCatalogMethod[];
}

interface RawCatalogComponent {
  services?: RawCatalogService[];
}

interface RawCatalog {
  components?: RawCatalogComponent[];
}

interface ConsoleMethodEntry {
  allowedConsole: boolean;
  servicePaths: string[];
}

type ConsoleCatalog = Map<string, Map<string, ConsoleMethodEntry>>;

interface WrapperDef {
  service: string;
  methodArgIndex: number;
  callNode?: ts.CallExpression;
}

interface ExtractedCall {
  file: string;
  line: number;
  service: string;
  method: string;
  via: string;
}

interface UnresolvedCall {
  file: string;
  line: number;
  callee: string;
  text: string;
}

interface ScanResult {
  calls: ExtractedCall[];
  unresolved: UnresolvedCall[];
}

interface VirtualFileMap {
  [absolutePath: string]: string;
}

function loadConsoleCatalog(rawYAML: string): ConsoleCatalog {
  const doc = parse(rawYAML) as RawCatalog | null;
  if (!doc || !Array.isArray(doc.components)) {
    throw new Error("无法解析 packages/servicecatalog/catalog.yaml");
  }

  const services: ConsoleCatalog = new Map();
  for (const component of doc.components) {
    for (const service of component.services ?? []) {
      const consoleName = service.console_name;
      if (!consoleName) continue;
      let methods = services.get(consoleName);
      if (!methods) {
        methods = new Map();
        services.set(consoleName, methods);
      }
      for (const method of service.methods ?? []) {
        if (!method.name) continue;
        // 与 packages/servicecatalog/acl.go 一致：省略 operators 表示 console 与 moox-cli 均可调用。
        const allowedConsole =
          method.operators === undefined || (Array.isArray(method.operators) && method.operators.includes("console"));
        const existing = methods.get(method.name);
        if (existing) {
          existing.allowedConsole = existing.allowedConsole || allowedConsole;
          if (service.path) existing.servicePaths.push(service.path);
        } else {
          methods.set(method.name, {
            allowedConsole,
            servicePaths: service.path ? [service.path] : []
          });
        }
      }
    }
  }
  return services;
}

function collectSourceFiles(directory: string): string[] {
  const files: string[] = [];
  for (const entry of readdirSync(directory, { withFileTypes: true })) {
    const fullPath = resolve(directory, entry.name);
    if (entry.isDirectory()) {
      if (entry.name === "__tests__") continue;
      files.push(...collectSourceFiles(fullPath));
      continue;
    }
    if (!/\.(ts|vue)$/.test(entry.name)) continue;
    if (/\.(test|spec)\.ts$/.test(entry.name)) continue;
    files.push(fullPath);
  }
  return files.sort();
}

function resolveImportTarget(fromFile: string, specifier: string, srcRoot: string, knownFiles?: Set<string>): string | null {
  let base: string;
  if (specifier.startsWith("@/")) {
    base = resolve(srcRoot, specifier.slice(2));
  } else if (specifier.startsWith(".")) {
    base = resolve(dirname(fromFile), specifier);
  } else {
    return null;
  }

  const candidates = [base, `${base}.ts`, resolve(base, "index.ts")];
  for (const candidate of candidates) {
    if (knownFiles) {
      if (knownFiles.has(candidate)) return candidate;
    } else if (existsSync(candidate) && statSync(candidate).isFile()) {
      return candidate;
    }
  }
  return null;
}

function parseSourceScripts(filePath: string, raw: string): ts.SourceFile[] {
  if (filePath.endsWith(".ts")) {
    return [ts.createSourceFile(filePath, raw, ts.ScriptTarget.Latest, true, ts.ScriptKind.TS)];
  }
  const scripts: ts.SourceFile[] = [];
  const scriptPattern = /<script\b[^>]*>([\s\S]*?)<\/script>/gi;
  let match: RegExpExecArray | null;
  let idx = 0;
  while ((match = scriptPattern.exec(raw)) !== null) {
    const prefix = raw.slice(0, match.index);
    const openTagLength = match[0].indexOf(">") + 1;
    const headerNewlines = (prefix + match[0].slice(0, openTagLength)).replace(/[^\n]/g, "");
    const paddedSource = `${headerNewlines}${match[1]}`;
    scripts.push(
      ts.createSourceFile(`${filePath}#script${idx++}.ts`, paddedSource, ts.ScriptTarget.Latest, true, ts.ScriptKind.TS)
    );
  }
  return scripts;
}

function resolveStringValues(expr: ts.Expression | undefined, constScope: Map<string, string[]>): string[] | null {
  if (!expr) return null;
  if (ts.isStringLiteral(expr) || ts.isNoSubstitutionTemplateLiteral(expr)) {
    return [expr.text];
  }
  if (
    ts.isParenthesizedExpression(expr) ||
    ts.isAsExpression(expr) ||
    ts.isSatisfiesExpression(expr) ||
    ts.isNonNullExpression(expr)
  ) {
    return resolveStringValues(expr.expression, constScope);
  }
  if (ts.isConditionalExpression(expr)) {
    const left = resolveStringValues(expr.whenTrue, constScope);
    const right = resolveStringValues(expr.whenFalse, constScope);
    return left && right ? [...left, ...right] : null;
  }
  if (ts.isTemplateExpression(expr)) {
    let parts = [expr.head.text];
    for (const span of expr.templateSpans) {
      const spanValues = resolveStringValues(span.expression, constScope);
      if (!spanValues) return null;
      const next: string[] = [];
      for (const prefix of parts) {
        for (const value of spanValues) {
          next.push(`${prefix}${value}${span.literal.text}`);
        }
      }
      parts = next;
    }
    return parts;
  }
  if (ts.isIdentifier(expr)) {
    return constScope.get(expr.text) ?? null;
  }
  return null;
}

function hasExportModifier(node: ts.Node): boolean {
  const modifiers = ts.canHaveModifiers(node) ? ts.getModifiers(node) : undefined;
  return Boolean(modifiers?.some(modifier => modifier.kind === ts.SyntaxKind.ExportKeyword));
}

function matchDirectCallTarget(
  callee: ts.LeftHandSideExpression,
  directCallNames: Set<string>,
  httpNamespaces: Set<string>
): string | null {
  if (ts.isIdentifier(callee) && directCallNames.has(callee.text)) {
    return callee.text;
  }
  if (
    ts.isPropertyAccessExpression(callee) &&
    ts.isIdentifier(callee.expression) &&
    httpNamespaces.has(callee.expression.text) &&
    callee.name.text === "call"
  ) {
    return `${callee.expression.text}.call`;
  }
  return null;
}

function matchWrapperTarget(
  callee: ts.LeftHandSideExpression,
  wrappers: Map<string, WrapperDef>,
  namespaceImports: Map<string, string>,
  exportedWrappers: Map<string, Map<string, WrapperDef>>
): { name: string; wrapper: WrapperDef } | null {
  if (ts.isIdentifier(callee)) {
    const wrapper = wrappers.get(callee.text);
    if (wrapper) return { name: callee.text, wrapper };
  }
  if (ts.isPropertyAccessExpression(callee) && ts.isIdentifier(callee.expression)) {
    const targetFile = namespaceImports.get(callee.expression.text);
    const wrapper = targetFile ? exportedWrappers.get(targetFile)?.get(callee.name.text) : undefined;
    if (wrapper) {
      return { name: `${callee.expression.text}.${callee.name.text}`, wrapper };
    }
  }
  return null;
}

function detectSingleServiceWrapper(
  fnNode: ts.FunctionLikeDeclarationBase,
  directCallNames: Set<string>,
  httpNamespaces: Set<string>,
  knownWrappers: Map<string, WrapperDef>,
  namespaceImports: Map<string, string>,
  exportedWrappers: Map<string, Map<string, WrapperDef>>,
  constScope: Map<string, string[]>
): WrapperDef | null {
  const paramNames = fnNode.parameters.map(param => (ts.isIdentifier(param.name) ? param.name.text : null));
  let totalRpcCalls = 0;
  let candidate: WrapperDef | null = null;

  const visit = (node: ts.Node) => {
    if (ts.isCallExpression(node)) {
      if (matchDirectCallTarget(node.expression, directCallNames, httpNamespaces)) {
        totalRpcCalls += 1;
        const [serviceArg, methodArg] = node.arguments;
        const services = resolveStringValues(serviceArg, constScope);
        if (services && services.length === 1 && methodArg && ts.isIdentifier(methodArg)) {
          const idx = paramNames.indexOf(methodArg.text);
          if (idx >= 0) {
            candidate = { service: services[0], methodArgIndex: idx, callNode: node };
          }
        }
      } else {
        const delegated = matchWrapperTarget(node.expression, knownWrappers, namespaceImports, exportedWrappers);
        if (delegated) {
          totalRpcCalls += 1;
          const methodArg = node.arguments[delegated.wrapper.methodArgIndex];
          if (methodArg && ts.isIdentifier(methodArg)) {
            const idx = paramNames.indexOf(methodArg.text);
            if (idx >= 0) {
              candidate = { service: delegated.wrapper.service, methodArgIndex: idx, callNode: node };
            }
          }
        }
      }
    }
    ts.forEachChild(node, visit);
  };

  if (fnNode.body) visit(fnNode.body);
  // 只有函数体内仅包含这一处 RPC 委托调用时，才视为单服务包装器，避免误伤含多个调用的普通业务函数。
  return totalRpcCalls === 1 ? candidate : null;
}

function scanRpcCalls(
  fileContents: VirtualFileMap,
  options: { webRoot: string; srcRoot: string; httpModulePath: string }
): ScanResult {
  const knownFiles = new Set(Object.keys(fileContents));
  knownFiles.add(options.httpModulePath);

  interface FileAnalysis {
    scripts: ts.SourceFile[];
    directCallNames: Set<string>;
    httpNamespaces: Set<string>;
    namedImports: Map<string, { target: string; importedName: string }>;
    namespaceImports: Map<string, string>;
    reExports: Array<{ exportName: string; target: string; importedName: string }>;
    topConstStrings: Map<string, string[]>;
    localWrappers: Map<string, WrapperDef>;
    wrapperCallNodes: Set<ts.CallExpression>;
  }

  const analyses = new Map<string, FileAnalysis>();

  for (const [filePath, raw] of Object.entries(fileContents)) {
    const scripts = parseSourceScripts(filePath, raw);
    const directCallNames = new Set<string>();
    const httpNamespaces = new Set<string>();
    const namedImports = new Map<string, { target: string; importedName: string }>();
    const namespaceImports = new Map<string, string>();
    const reExports: Array<{ exportName: string; target: string; importedName: string }> = [];
    const topConstStrings = new Map<string, string[]>();

    for (const sf of scripts) {
      for (const stmt of sf.statements) {
        if (ts.isImportDeclaration(stmt) && ts.isStringLiteral(stmt.moduleSpecifier)) {
          const target = resolveImportTarget(filePath, stmt.moduleSpecifier.text, options.srcRoot, knownFiles);
          if (!target || !stmt.importClause?.namedBindings) continue;
          const bindings = stmt.importClause.namedBindings;
          if (ts.isNamedImports(bindings)) {
            for (const element of bindings.elements) {
              const importedName = element.propertyName ? element.propertyName.text : element.name.text;
              const localName = element.name.text;
              namedImports.set(localName, { target, importedName });
              if (target === options.httpModulePath && importedName === "call") {
                directCallNames.add(localName);
              }
            }
          } else if (ts.isNamespaceImport(bindings)) {
            namespaceImports.set(bindings.name.text, target);
            if (target === options.httpModulePath) {
              httpNamespaces.add(bindings.name.text);
            }
          }
        } else if (
          ts.isExportDeclaration(stmt) &&
          stmt.moduleSpecifier &&
          ts.isStringLiteral(stmt.moduleSpecifier) &&
          stmt.exportClause &&
          ts.isNamedExports(stmt.exportClause)
        ) {
          const target = resolveImportTarget(filePath, stmt.moduleSpecifier.text, options.srcRoot, knownFiles);
          if (!target) continue;
          for (const element of stmt.exportClause.elements) {
            const importedName = element.propertyName ? element.propertyName.text : element.name.text;
            const exportName = element.name.text;
            reExports.push({ exportName, target, importedName });
          }
        } else if (ts.isVariableStatement(stmt) && (stmt.declarationList.flags & ts.NodeFlags.Const) !== 0) {
          for (const decl of stmt.declarationList.declarations) {
            if (ts.isIdentifier(decl.name) && decl.initializer) {
              const values = resolveStringValues(decl.initializer, topConstStrings);
              if (values) topConstStrings.set(decl.name.text, values);
            }
          }
        }
      }
    }

    analyses.set(filePath, {
      scripts,
      directCallNames,
      httpNamespaces,
      namedImports,
      namespaceImports,
      reExports,
      topConstStrings,
      localWrappers: new Map(),
      wrapperCallNodes: new Set()
    });
  }

  // 不动点迭代：自动识别各文件内的单服务包装器（含跨文件导出、重导出与多层包装）。
  const exportedWrappers = new Map<string, Map<string, WrapperDef>>();
  const exportedDirectCalls = new Map<string, Set<string>>();
  exportedDirectCalls.set(options.httpModulePath, new Set(["call"]));

  let changed = true;
  while (changed) {
    changed = false;
    for (const [filePath, info] of analyses) {
      for (const [localName, imp] of info.namedImports) {
        if (exportedDirectCalls.get(imp.target)?.has(imp.importedName) && !info.directCallNames.has(localName)) {
          info.directCallNames.add(localName);
          changed = true;
        }
      }
      for (const reExport of info.reExports) {
        if (exportedDirectCalls.get(reExport.target)?.has(reExport.importedName)) {
          let set = exportedDirectCalls.get(filePath);
          if (!set) {
            set = new Set();
            exportedDirectCalls.set(filePath, set);
          }
          if (!set.has(reExport.exportName)) {
            set.add(reExport.exportName);
            changed = true;
          }
        }
        const wrapped = exportedWrappers.get(reExport.target)?.get(reExport.importedName);
        if (wrapped) {
          let map = exportedWrappers.get(filePath);
          if (!map) {
            map = new Map();
            exportedWrappers.set(filePath, map);
          }
          if (!map.has(reExport.exportName)) {
            map.set(reExport.exportName, { service: wrapped.service, methodArgIndex: wrapped.methodArgIndex });
            changed = true;
          }
        }
      }

      const visibleWrappers = new Map(info.localWrappers);
      for (const [localName, imp] of info.namedImports) {
        const importedWrapper = exportedWrappers.get(imp.target)?.get(imp.importedName);
        if (importedWrapper) visibleWrappers.set(localName, importedWrapper);
      }

      for (const sf of info.scripts) {
        for (const stmt of sf.statements) {
          const exported = hasExportModifier(stmt);
          if (ts.isFunctionDeclaration(stmt) && stmt.name && !info.localWrappers.has(stmt.name.text)) {
            const detected = detectSingleServiceWrapper(
              stmt,
              info.directCallNames,
              info.httpNamespaces,
              visibleWrappers,
              info.namespaceImports,
              exportedWrappers,
              info.topConstStrings
            );
            if (detected) {
              info.localWrappers.set(stmt.name.text, detected);
              if (detected.callNode) info.wrapperCallNodes.add(detected.callNode);
              if (exported) {
                let map = exportedWrappers.get(filePath);
                if (!map) {
                  map = new Map();
                  exportedWrappers.set(filePath, map);
                }
                map.set(stmt.name.text, { service: detected.service, methodArgIndex: detected.methodArgIndex });
              }
              changed = true;
            }
          } else if (ts.isVariableStatement(stmt)) {
            for (const decl of stmt.declarationList.declarations) {
              if (
                ts.isIdentifier(decl.name) &&
                decl.initializer &&
                (ts.isArrowFunction(decl.initializer) || ts.isFunctionExpression(decl.initializer)) &&
                !info.localWrappers.has(decl.name.text)
              ) {
                const detected = detectSingleServiceWrapper(
                  decl.initializer,
                  info.directCallNames,
                  info.httpNamespaces,
                  visibleWrappers,
                  info.namespaceImports,
                  exportedWrappers,
                  info.topConstStrings
                );
                if (detected) {
                  info.localWrappers.set(decl.name.text, detected);
                  if (detected.callNode) info.wrapperCallNodes.add(detected.callNode);
                  if (exported) {
                    let map = exportedWrappers.get(filePath);
                    if (!map) {
                      map = new Map();
                      exportedWrappers.set(filePath, map);
                    }
                    map.set(decl.name.text, { service: detected.service, methodArgIndex: detected.methodArgIndex });
                  }
                  changed = true;
                }
              }
            }
          }
        }
      }
    }
  }

  const calls: ExtractedCall[] = [];
  const unresolved: UnresolvedCall[] = [];

  for (const [filePath, info] of analyses) {
    const relPath = relative(options.webRoot, filePath);
    const allWrappers = new Map(info.localWrappers);
    for (const [localName, imp] of info.namedImports) {
      const importedWrapper = exportedWrappers.get(imp.target)?.get(imp.importedName);
      if (importedWrapper) allWrappers.set(localName, importedWrapper);
    }

    for (const sf of info.scripts) {
      const visit = (node: ts.Node, scope: Map<string, string[]>) => {
        let nextScope = scope;
        if (ts.isBlock(node) || ts.isSourceFile(node)) {
          nextScope = new Map(scope);
          for (const stmt of node.statements) {
            if (ts.isVariableStatement(stmt) && (stmt.declarationList.flags & ts.NodeFlags.Const) !== 0) {
              for (const decl of stmt.declarationList.declarations) {
                if (ts.isIdentifier(decl.name) && decl.initializer) {
                  const values = resolveStringValues(decl.initializer, nextScope);
                  if (values) nextScope.set(decl.name.text, values);
                }
              }
            }
          }
        }

        if (ts.isCallExpression(node) && !info.wrapperCallNodes.has(node)) {
          const line = sf.getLineAndCharacterOfPosition(node.getStart(sf)).line + 1;
          const directName = matchDirectCallTarget(node.expression, info.directCallNames, info.httpNamespaces);
          if (directName) {
            const services = resolveStringValues(node.arguments[0], nextScope);
            const methods = resolveStringValues(node.arguments[1], nextScope);
            if (!services || !methods) {
              unresolved.push({ file: relPath, line, callee: directName, text: node.getText(sf) });
            } else {
              for (const service of services) {
                for (const method of methods) {
                  calls.push({ file: relPath, line, service, method, via: directName });
                }
              }
            }
          } else {
            const wrapped = matchWrapperTarget(node.expression, allWrappers, info.namespaceImports, exportedWrappers);
            if (wrapped) {
              const methods = resolveStringValues(node.arguments[wrapped.wrapper.methodArgIndex], nextScope);
              if (!methods) {
                unresolved.push({ file: relPath, line, callee: wrapped.name, text: node.getText(sf) });
              } else {
                for (const method of methods) {
                  calls.push({
                    file: relPath,
                    line,
                    service: wrapped.wrapper.service,
                    method,
                    via: wrapped.name
                  });
                }
              }
            }
          }
        }

        ts.forEachChild(node, child => visit(child, nextScope));
      };

      visit(sf, info.topConstStrings);
    }
  }

  return { calls, unresolved };
}

function validateCallsAgainstCatalog(calls: ExtractedCall[], catalog: ConsoleCatalog): string[] {
  const violations: string[] = [];
  for (const entry of calls) {
    const methods = catalog.get(entry.service);
    if (!methods) {
      violations.push(`${entry.file}:${entry.line} (${entry.via}): 未知或未暴露给控制台的服务 "${entry.service}"`);
      continue;
    }
    const methodInfo = methods.get(entry.method);
    if (!methodInfo) {
      violations.push(`${entry.file}:${entry.line} (${entry.via}): catalog.yaml 中不存在 "${entry.service}/${entry.method}"`);
      continue;
    }
    if (!methodInfo.allowedConsole) {
      violations.push(
        `${entry.file}:${entry.line} (${entry.via}): "${entry.service}/${entry.method}" 未对 console 放行（${methodInfo.servicePaths.join(", ")}）`
      );
    }
  }
  return violations;
}

describe("frontend API catalog contract", () => {
  const realCatalog = loadConsoleCatalog(readFileSync(CATALOG_PATH, "utf8"));

  it("全量 web/src 调用的 (service, method) 均在 catalog.yaml 中存在且对 console 放行", () => {
    const files: VirtualFileMap = {};
    for (const filePath of collectSourceFiles(SRC_ROOT)) {
      files[filePath] = readFileSync(filePath, "utf8");
    }

    const { calls, unresolved } = scanRpcCalls(files, {
      webRoot: WEB_ROOT,
      srcRoot: SRC_ROOT,
      httpModulePath: HTTP_MODULE_PATH
    });

    expect(
      unresolved,
      `存在无法静态解析的 RPC 调用：\n${unresolved.map(u => `${u.file}:${u.line} ${u.text}`).join("\n")}`
    ).toEqual([]);

    // 确认扫描确实覆盖了直调与各类单服务包装器，防止解析失效导致空通过。
    expect(calls.length).toBeGreaterThan(100);
    const pairs = new Set(calls.map(c => `${c.service}/${c.method}`));
    expect(pairs.has("collector/GetTaskList")).toBe(true);
    expect(calls.some(c => c.file === "src/views/home/home.vue" && c.service === "collector" && c.method === "GetTaskList")).toBe(
      true
    );
    expect(pairs.has("factor-mgr/ListFactors")).toBe(true);
    expect(pairs.has("archive/ListArchiveTasks")).toBe(true);
    expect(pairs.has("strategy/StartReplay")).toBe(true);
    expect(pairs.has("storage/QueryTimeSeriesRows")).toBe(true);
    expect(pairs.has("trade/ListTradingAccounts")).toBe(true);
    expect(pairs.has("monitor/GetHealthOverview")).toBe(true);
    expect(pairs.has("secret/ListSecrets")).toBe(true);

    const violations = validateCallsAgainstCatalog(calls, realCatalog);
    expect(violations, `前端 RPC 调用与 catalog.yaml 存在漂移：\n${violations.join("\n")}`).toEqual([]);
  });

  it("能识别直调、Vue 视图调用、本地/跨文件单服务包装器，并拦下不存在、未对 console 放行及动态未解析的调用", () => {
    const fakeRoot = "/virtual-web";
    const fakeSrc = "/virtual-web/src";
    const fakeHttp = "/virtual-web/src/api/http.ts";
    const files: VirtualFileMap = {
      "/virtual-web/src/api/factor/http.ts": `
        import { call } from "@/api/http";
        export function callFactor(method: string, req: object) {
          return call("factor-mgr", method, req);
        }
      `,
      "/virtual-web/src/api/wrappers.ts": `
        import { call, call as callAdmin } from "@/api/http";
        import * as http from "@/api/http";
        import { callFactor } from "./factor/http";

        const callArchive = (method: string, req: object) => call("archive", method, req);
        function callStrategy(method: string, req: object) { return call("strategy", method, req); }
        const storageCall = (method: string, req: object) => call("storage", method, req);
        const callCollector = (method: string, req: object) => call("collector", method, req);
        const callMonitor = (method: string, req: object) => call("monitor", method, req);
        const callTrade = (method: string, req: object) => call("trade", method, req);

        export function run(flag: boolean, dynamicMethod: string) {
          callAdmin("sysdeploy", "ListHosts", {});
          http.call("auth", "GetUserInfo", {});
          callFactor("ListFactors", {});
          callFactor("BindFactorTask", {});
          callArchive("ListArchiveTasks", {});
          callStrategy("NonExistentReplay", {});
          storageCall("CountTimeSeriesRows", {});
          storageCall("ReadRows", {});
          callCollector(flag ? "GetTaskList" : "SyncSubjects", {});
          callMonitor("GetHealthOverview", {});
          callTrade("ListTradingAccounts", {});
          call("unknown-svc", "Ping", {});
          callCollector(dynamicMethod, {});
        }
      `,
      "/virtual-web/src/views/demo.vue": `
        <template><div /></template>
        <script setup lang="ts">
        import { call } from "@/api/http";
        call("collector", "GetTaskList", {});
        </script>
      `
    };

    const result = scanRpcCalls(files, {
      webRoot: fakeRoot,
      srcRoot: fakeSrc,
      httpModulePath: fakeHttp
    });

    expect(result.unresolved).toHaveLength(1);
    expect(result.unresolved[0]?.callee).toBe("callCollector");

    // storage/CountTimeSeriesRows 在 PrimaryStore 仅限 moox-cli，但在 DataView 对 console 放行，应通过。
    const extractedPairs = result.calls.map(c => `${c.service}/${c.method}`);
    expect(extractedPairs).toContain("storage/CountTimeSeriesRows");
    expect(extractedPairs).toContain("sysdeploy/ListHosts");
    expect(extractedPairs).toContain("auth/GetUserInfo");
    expect(extractedPairs).toContain("factor-mgr/ListFactors");
    expect(extractedPairs).toContain("archive/ListArchiveTasks");
    expect(extractedPairs).toContain("monitor/GetHealthOverview");
    expect(extractedPairs).toContain("trade/ListTradingAccounts");
    expect(result.calls.some(c => c.file === "src/views/demo.vue" && c.method === "GetTaskList")).toBe(true);

    const violations = validateCallsAgainstCatalog(result.calls, realCatalog);
    expect(violations).toHaveLength(5);
    expect(violations.some(v => v.includes("factor-mgr/BindFactorTask") && v.includes("未对 console 放行"))).toBe(true);
    expect(violations.some(v => v.includes("strategy/NonExistentReplay") && v.includes("不存在"))).toBe(true);
    expect(violations.some(v => v.includes("storage/ReadRows") && v.includes("未对 console 放行"))).toBe(true);
    expect(violations.some(v => v.includes("collector/SyncSubjects") && v.includes("未对 console 放行"))).toBe(true);
    expect(violations.some(v => v.includes('未知或未暴露给控制台的服务 "unknown-svc"'))).toBe(true);
  });
});
