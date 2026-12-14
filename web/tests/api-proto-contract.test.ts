// @vitest-environment node
//
// 手抄的请求、响应类型与 proto 的对照测试。
// 从 src/api 里每一处 call（以及包装它的 callXxx）出发，用 TypeScript 类型检查器取出请求、响应类型，
// 按服务目录（packages/servicecatalog/catalog.yaml）找到对应的 proto 方法，逐字段递归比对。线上的 JSON 规则
// （int64 是数字字符串、枚举是数字、未设置字段怎样表示）写在 src/api/http.ts 开头，这里按那份约定检查。
import { readFileSync, readdirSync } from "node:fs";
import { relative, resolve } from "node:path";
import ts from "typescript";
import { describe, expect, it } from "vitest";
import { parse } from "yaml";

const WEB_ROOT = resolve(__dirname, "..");
const REPO_ROOT = resolve(WEB_ROOT, "..");
const SRC_ROOT = resolve(WEB_ROOT, "src");
const API_ROOT = resolve(SRC_ROOT, "api");
const HTTP_MODULE_PATH = resolve(API_ROOT, "http.ts");
const CATALOG_PATH = resolve(REPO_ROOT, "packages/servicecatalog/catalog.yaml");

// ========== proto 解析 ==========

const SCALARS = new Set([
  "double",
  "float",
  "int32",
  "int64",
  "uint32",
  "uint64",
  "sint32",
  "sint64",
  "fixed32",
  "fixed64",
  "sfixed32",
  "sfixed64",
  "bool",
  "string",
  "bytes"
]);
// 64 位整数在 JSON 里是数字字符串
const INT64_SCALARS = new Set(["int64", "uint64", "sint64", "fixed64", "sfixed64"]);
// 引用但不解析的知名类型：Struct、Value、ListValue 是任意 JSON
const WELL_KNOWN_JSON = new Set(["google.protobuf.Struct", "google.protobuf.Value", "google.protobuf.ListValue"]);

interface ProtoField {
  name: string;
  /** 标量名，或解析后的消息、枚举全名 */
  type: string;
  repeated: boolean;
  map?: { key: string; value: string };
  /** oneof 成员与 proto3 optional：未设置时 JSON 里不出现 */
  omittedWhenUnset: boolean;
  /** 所属 oneof 的名字 */
  oneof?: string;
}

interface ProtoMessage {
  fullName: string;
  fields: ProtoField[];
}

interface ProtoEnum {
  fullName: string;
  values: Map<string, number>;
}

interface ProtoRpc {
  request: string;
  response: string;
}

interface ProtoSchema {
  messages: Map<string, ProtoMessage>;
  enums: Map<string, ProtoEnum>;
  /** 服务全名（包名.服务名）→ 方法名 → 请求、响应消息全名 */
  services: Map<string, Map<string, ProtoRpc>>;
}

function stripProtoComments(source: string): string {
  return source.replace(/\/\*[\s\S]*?\*\//g, "").replace(/\/\/[^\n]*/g, "");
}

function tokenizeProto(source: string): string[] {
  const tokens: string[] = [];
  const re = /\s*("(?:[^"\\]|\\.)*"|'(?:[^'\\]|\\.)*'|[A-Za-z_.][A-Za-z0-9_.]*|-?\d+(?:\.\d+)?|[{}()<>;=,[\]:])/gy;
  const cleaned = stripProtoComments(source);
  let match: RegExpExecArray | null;
  let end = 0;
  while ((match = re.exec(cleaned)) !== null) {
    tokens.push(match[1]);
    end = re.lastIndex;
  }
  if (cleaned.slice(end).trim() !== "") {
    throw new Error(`proto 无法分词：${cleaned.slice(end, end + 40)}`);
  }
  return tokens;
}

interface RawField extends Omit<ProtoField, "type" | "map"> {
  type: string;
  map?: { key: string; value: string };
}

interface RawFile {
  pkg: string;
  messages: Array<{ name: string; fields: RawField[] }>;
  enums: ProtoEnum[];
  services: Array<{ name: string; rpcs: Array<{ name: string; request: string; response: string }> }>;
}

/** 解析一个 proto 文件。不支持嵌套的 message、enum 和 extend：真出现时报错，由人补上解析。 */
export function parseProtoFile(source: string, file = "<proto>"): RawFile {
  const tokens = tokenizeProto(source);
  let pos = 0;
  const peek = () => tokens[pos];
  const next = () => {
    if (pos >= tokens.length) throw new Error(`${file}：意外结束`);
    return tokens[pos++];
  };
  const expect = (token: string) => {
    const got = next();
    if (got !== token) throw new Error(`${file}：期望 ${token}，实际 ${got}`);
  };
  // 跳过到当前层级的分号（含 option 的聚合值 {...}）
  const skipStatement = () => {
    let depth = 0;
    for (;;) {
      const token = next();
      if (token === "{" || token === "[" || token === "(") depth += 1;
      else if (token === "}" || token === "]" || token === ")") depth -= 1;
      else if (token === ";" && depth === 0) return;
    }
  };
  const skipBracketOptions = () => {
    if (peek() !== "[") return;
    let depth = 0;
    do {
      const token = next();
      if (token === "[") depth += 1;
      else if (token === "]") depth -= 1;
    } while (depth > 0);
  };
  const raw: RawFile = { pkg: "", messages: [], enums: [], services: [] };

  const parseField = (label: string, oneof?: string): RawField => {
    let repeated = false;
    let omitted = oneof !== undefined;
    let first = label;
    if (first === "repeated") {
      repeated = true;
      first = next();
    } else if (first === "optional") {
      omitted = true;
      first = next();
    }
    let field: RawField;
    if (first === "map") {
      expect("<");
      const key = next();
      expect(",");
      const value = next();
      expect(">");
      field = { name: next(), type: "map", repeated: false, map: { key, value }, omittedWhenUnset: false };
    } else {
      field = { name: next(), type: first, repeated, omittedWhenUnset: omitted, ...(oneof ? { oneof } : {}) };
    }
    expect("=");
    next();
    skipBracketOptions();
    expect(";");
    return field;
  };

  const parseMessage = () => {
    const name = next();
    expect("{");
    const fields: RawField[] = [];
    while (peek() !== "}") {
      const token = next();
      if (token === ";") continue;
      if (token === "option" || token === "reserved" || token === "extensions") {
        skipStatement();
      } else if (token === "message" || token === "enum" || token === "extend" || token === "group") {
        throw new Error(`${file}：message ${name} 里有嵌套的 ${token}，对照测试还不支持，请补上解析`);
      } else if (token === "oneof") {
        const oneof = next();
        expect("{");
        while (peek() !== "}") {
          const inner = next();
          if (inner === ";") continue;
          if (inner === "option") skipStatement();
          else fields.push(parseField(inner, oneof));
        }
        expect("}");
      } else {
        fields.push(parseField(token));
      }
    }
    expect("}");
    raw.messages.push({ name, fields });
  };

  const parseEnum = () => {
    const name = next();
    expect("{");
    const values = new Map<string, number>();
    while (peek() !== "}") {
      const token = next();
      if (token === ";") continue;
      if (token === "option" || token === "reserved") {
        skipStatement();
        continue;
      }
      expect("=");
      const value = Number(next());
      skipBracketOptions();
      expect(";");
      if (values.has(token)) throw new Error(`${file}：enum ${name} 有重复成员 ${token}`);
      values.set(token, value);
    }
    expect("}");
    raw.enums.push({ fullName: name, values });
  };

  const parseService = () => {
    const name = next();
    expect("{");
    const rpcs: RawFile["services"][number]["rpcs"] = [];
    while (peek() !== "}") {
      const token = next();
      if (token === ";") continue;
      if (token === "option") {
        skipStatement();
        continue;
      }
      if (token !== "rpc") throw new Error(`${file}：service ${name} 里有不认识的 ${token}`);
      const rpcName = next();
      expect("(");
      let request = next();
      if (request === "stream") request = next();
      expect(")");
      expect("returns");
      expect("(");
      let response = next();
      if (response === "stream") response = next();
      expect(")");
      if (peek() === "{") {
        // rpc 带 option 块
        next();
        while (peek() !== "}") skipStatement();
        expect("}");
      } else {
        expect(";");
      }
      rpcs.push({ name: rpcName, request, response });
    }
    expect("}");
    raw.services.push({ name, rpcs });
  };

  while (pos < tokens.length) {
    const token = next();
    if (token === ";") continue;
    if (token === "package") {
      raw.pkg = next();
      expect(";");
    } else if (token === "syntax" || token === "edition" || token === "import" || token === "option") {
      skipStatement();
    } else if (token === "message") {
      parseMessage();
    } else if (token === "enum") {
      parseEnum();
    } else if (token === "service") {
      parseService();
    } else {
      throw new Error(`${file}：顶层有不认识的 ${token}`);
    }
  }
  return raw;
}

/** 把多个 proto 文件合成一份带全名的 schema，按 proto 的作用域规则解析类型名。 */
export function buildProtoSchema(files: Record<string, string>): ProtoSchema {
  const parsed = Object.entries(files).map(([file, source]) => ({ file, raw: parseProtoFile(source, file) }));
  const qualify = (pkg: string, name: string) => (pkg ? `${pkg}.${name}` : name);
  const typeNames = new Set<string>();
  for (const { raw } of parsed) {
    for (const message of raw.messages) typeNames.add(qualify(raw.pkg, message.name));
    for (const item of raw.enums) typeNames.add(qualify(raw.pkg, item.fullName));
  }
  const resolveType = (pkg: string, name: string, where: string): string => {
    if (SCALARS.has(name)) return name;
    const bare = name.startsWith(".") ? name.slice(1) : name;
    if (WELL_KNOWN_JSON.has(bare)) return bare;
    if (name.startsWith(".")) {
      if (typeNames.has(bare)) return bare;
    } else {
      const scopes = pkg ? pkg.split(".") : [];
      for (let i = scopes.length; i >= 0; i -= 1) {
        const candidate = [...scopes.slice(0, i), bare].join(".");
        if (typeNames.has(candidate)) return candidate;
      }
    }
    throw new Error(`${where}：找不到类型 ${name}`);
  };

  const schema: ProtoSchema = { messages: new Map(), enums: new Map(), services: new Map() };
  for (const { file, raw } of parsed) {
    for (const item of raw.enums) {
      const fullName = qualify(raw.pkg, item.fullName);
      schema.enums.set(fullName, { fullName, values: item.values });
    }
    for (const message of raw.messages) {
      const fullName = qualify(raw.pkg, message.name);
      schema.messages.set(fullName, {
        fullName,
        fields: message.fields.map(field => {
          const where = `${file} ${fullName}.${field.name}`;
          if (field.map) {
            return {
              ...field,
              map: { key: field.map.key, value: resolveType(raw.pkg, field.map.value, where) }
            };
          }
          return { ...field, type: resolveType(raw.pkg, field.type, where) };
        })
      });
    }
    for (const service of raw.services) {
      const rpcs = new Map<string, ProtoRpc>();
      for (const rpc of service.rpcs) {
        const where = `${file} ${service.name}.${rpc.name}`;
        rpcs.set(rpc.name, {
          request: resolveType(raw.pkg, rpc.request, where),
          response: resolveType(raw.pkg, rpc.response, where)
        });
      }
      schema.services.set(qualify(raw.pkg, service.name), rpcs);
    }
  }
  return schema;
}

function collectProtoFiles(directory: string): string[] {
  return readdirSync(directory, { withFileTypes: true }).flatMap(entry => {
    const path = resolve(directory, entry.name);
    if (entry.isDirectory()) return entry.name === "node_modules" || entry.name.startsWith(".") ? [] : collectProtoFiles(path);
    return entry.name.endsWith(".proto") ? [path] : [];
  });
}

function loadRepoProtoSchema(): ProtoSchema {
  const files: Record<string, string> = {};
  for (const root of ["modules", "packages"]) {
    for (const path of collectProtoFiles(resolve(REPO_ROOT, root))) {
      files[relative(REPO_ROOT, path)] = readFileSync(path, "utf8");
    }
  }
  return buildProtoSchema(files);
}

/** 枚举成员在前端常量对象里的键：proto 成员名去掉“枚举名大写下划线_”前缀（全部成员都带这个前缀时）。 */
export function enumKeys(item: ProtoEnum): Map<string, number> {
  const simple = item.fullName.slice(item.fullName.lastIndexOf(".") + 1);
  const prefix = `${simple.replace(/([a-z0-9])([A-Z])/g, "$1_$2").toUpperCase()}_`;
  const names = [...item.values.keys()];
  const strip = names.every(name => name.startsWith(prefix) && name.length > prefix.length);
  return new Map([...item.values].map(([name, value]) => [strip ? name.slice(prefix.length) : name, value]));
}

// ========== 服务目录 ==========

/** console_name → 方法名 → 服务全名（可能多个） */
type ConsoleMethods = Map<string, Map<string, string[]>>;

function loadConsoleMethods(): ConsoleMethods {
  const doc = parse(readFileSync(CATALOG_PATH, "utf8")) as {
    components?: Array<{ services?: Array<{ path?: string; console_name?: string; methods?: Array<{ name?: string }> }> }>;
  };
  const result: ConsoleMethods = new Map();
  for (const component of doc.components ?? []) {
    for (const service of component.services ?? []) {
      if (!service.console_name || !service.path) continue;
      const methods = result.get(service.console_name) ?? new Map<string, string[]>();
      result.set(service.console_name, methods);
      for (const method of service.methods ?? []) {
        if (!method.name) continue;
        methods.set(method.name, [...(methods.get(method.name) ?? []), service.path]);
      }
    }
  }
  return result;
}

// ========== TypeScript 一侧 ==========

interface CallSite {
  where: string;
  service: string;
  method: string;
  request?: ts.Type;
  /** 实际传入的请求实参的类型（可能比声明的请求类型更宽，多带字段会被服务端拒绝） */
  argument?: ts.Type;
  response: ts.Type;
}

interface Wrapper {
  service: string;
  methodIndex: number;
  requestIndex: number;
}

interface ContractInput {
  program: ts.Program;
  httpModulePath: string;
  /** 要扫描调用点的文件（绝对路径） */
  apiFiles: string[];
  /** src/api 以外的文件：其中不得调用 call 或任何包装函数 */
  consumerFiles?: string[];
  schema: ProtoSchema;
  consoleMethods: ConsoleMethods;
  /** 报错里显示的路径的根 */
  displayRoot: string;
}

interface ContractResult {
  errors: string[];
  calls: CallSite[];
  checkedEnums: Set<string>;
}

type Mode = "request" | "response";

function functionLike(node: ts.Node | undefined): ts.SignatureDeclaration | undefined {
  if (!node) return undefined;
  if (
    ts.isFunctionDeclaration(node) ||
    ts.isArrowFunction(node) ||
    ts.isFunctionExpression(node) ||
    ts.isMethodDeclaration(node)
  ) {
    return node;
  }
  if (ts.isVariableDeclaration(node) && node.initializer) return functionLike(node.initializer);
  return undefined;
}

function enclosingFunction(node: ts.Node): ts.SignatureDeclaration | undefined {
  for (let current = node.parent; current; current = current.parent) {
    if (
      ts.isFunctionDeclaration(current) ||
      ts.isArrowFunction(current) ||
      ts.isFunctionExpression(current) ||
      ts.isMethodDeclaration(current)
    ) {
      return current;
    }
  }
  return undefined;
}

function literalStrings(checker: ts.TypeChecker, node: ts.Expression | undefined): string[] | null {
  if (!node) return null;
  const type = checker.getTypeAtLocation(node);
  const members = type.isUnion() ? type.types : [type];
  if (members.every(member => member.isStringLiteral())) return members.map(member => (member as ts.StringLiteralType).value);
  return null;
}

export function checkApiContract(input: ContractInput): ContractResult {
  const { program, schema, consoleMethods } = input;
  const checker = program.getTypeChecker();
  const errors: string[] = [];
  const calls: CallSite[] = [];
  const checkedEnums = new Set<string>();
  const display = (node: ts.Node) => {
    const sf = node.getSourceFile();
    const { line } = sf.getLineAndCharacterOfPosition(node.getStart());
    return `${relative(input.displayRoot, sf.fileName)}:${line + 1}`;
  };

  const httpFile = program.getSourceFile(input.httpModulePath);
  if (!httpFile) throw new Error(`程序里没有 ${input.httpModulePath}`);
  const callDecl = httpFile.statements.find(
    (stmt): stmt is ts.FunctionDeclaration => ts.isFunctionDeclaration(stmt) && stmt.name?.text === "call"
  );
  if (!callDecl) throw new Error("http.ts 里没有 call");

  // 调用目标的声明：别名导入解开到原始声明
  const targetOf = (node: ts.CallExpression): ts.SignatureDeclaration | undefined => {
    let symbol = checker.getSymbolAtLocation(node.expression);
    if (symbol && symbol.flags & ts.SymbolFlags.Alias) symbol = checker.getAliasedSymbol(symbol);
    return functionLike(symbol?.valueDeclaration ?? symbol?.declarations?.[0]);
  };

  const apiSources = input.apiFiles.map(file => {
    const sf = program.getSourceFile(file);
    if (!sf) throw new Error(`程序里没有 ${file}`);
    return sf;
  });
  const allCalls: ts.CallExpression[] = [];
  for (const sf of apiSources) {
    const visit = (node: ts.Node) => {
      if (ts.isCallExpression(node)) allCalls.push(node);
      ts.forEachChild(node, visit);
    };
    visit(sf);
  }

  // 包装函数：函数体把自己的某个参数当作方法名转给 call 或另一个包装函数，服务名是字面量。不动点迭代识别多层包装。
  const wrappers = new Map<ts.SignatureDeclaration, Wrapper>();
  const wrapperInnerCalls = new Set<ts.CallExpression>();
  for (let changed = true; changed; ) {
    changed = false;
    for (const node of allCalls) {
      if (wrapperInnerCalls.has(node)) continue;
      const target = targetOf(node);
      if (!target) continue;
      let service: string | null = null;
      let methodArg: ts.Expression | undefined;
      let requestArg: ts.Expression | undefined;
      if (target === callDecl) {
        const services = literalStrings(checker, node.arguments[0]);
        service = services?.length === 1 ? services[0] : null;
        methodArg = node.arguments[1];
        requestArg = node.arguments[2];
      } else if (wrappers.has(target)) {
        const inner = wrappers.get(target)!;
        service = inner.service;
        methodArg = node.arguments[inner.methodIndex];
        requestArg = node.arguments[inner.requestIndex];
      } else {
        continue;
      }
      const fn = enclosingFunction(node);
      if (!fn || !service || !methodArg || !ts.isIdentifier(methodArg)) continue;
      const names = fn.parameters.map(param => (ts.isIdentifier(param.name) ? param.name.text : ""));
      const methodIndex = names.indexOf(methodArg.text);
      if (methodIndex < 0) continue;
      const requestIndex = requestArg && ts.isIdentifier(requestArg) ? names.indexOf(requestArg.text) : -1;
      if (requestIndex < 0) {
        errors.push(`${display(node)}：包装函数要把请求体作为参数原样转交`);
        continue;
      }
      wrappers.set(fn, { service, methodIndex, requestIndex });
      wrapperInnerCalls.add(node);
      changed = true;
    }
  }

  // src/api 以外不得调用 call 或包装函数：按调用目标判定，不管是命名导入、命名空间导入还是再导出
  for (const file of input.consumerFiles ?? []) {
    const sf = program.getSourceFile(file);
    if (!sf) throw new Error(`程序里没有 ${file}`);
    const visit = (node: ts.Node) => {
      if (ts.isCallExpression(node)) {
        const target = targetOf(node);
        if (target && (target === callDecl || wrappers.has(target))) {
          errors.push(`${display(node)}：src/api 以外不得直接调用 call 或它的包装函数，请在 src/api 里写好接口函数再调用`);
        }
      }
      ts.forEachChild(node, visit);
    };
    visit(sf);
  }

  // 每一处调用：取服务名、方法名，以及实例化后的请求、响应类型
  for (const node of allCalls) {
    if (wrapperInnerCalls.has(node)) continue;
    const target = targetOf(node);
    if (!target) continue;
    let services: string[] | null;
    let methods: string[] | null;
    let requestIndex: number;
    if (target === callDecl) {
      services = literalStrings(checker, node.arguments[0]);
      methods = literalStrings(checker, node.arguments[1]);
      requestIndex = 2;
    } else if (wrappers.has(target)) {
      const wrapper = wrappers.get(target)!;
      services = [wrapper.service];
      methods = literalStrings(checker, node.arguments[wrapper.methodIndex]);
      requestIndex = wrapper.requestIndex;
    } else {
      continue;
    }
    if (!services || !methods) {
      errors.push(`${display(node)}：服务名和方法名要写成字面量，否则对照测试查不到`);
      continue;
    }
    const signature = checker.getResolvedSignature(node);
    if (!signature) {
      errors.push(`${display(node)}：解析不出调用签名`);
      continue;
    }
    const requestParam = signature.parameters[requestIndex];
    const request = requestParam ? checker.getTypeOfSymbolAtLocation(requestParam, node) : undefined;
    const requestArg = node.arguments[requestIndex];
    const argument = requestArg ? checker.getTypeAtLocation(requestArg) : undefined;
    const response = checker.getAwaitedType(signature.getReturnType()) ?? signature.getReturnType();
    for (const service of services) {
      for (const method of methods) calls.push({ where: display(node), service, method, request, argument, response });
    }
  }

  // ---------- 逐字段比对 ----------
  const visited = new Map<ts.Type, Set<string>>();

  const isNullish = (type: ts.Type) => (type.flags & (ts.TypeFlags.Null | ts.TypeFlags.Undefined | ts.TypeFlags.Void)) !== 0;
  const membersOf = (type: ts.Type) => (type.isUnion() ? type.types : [type]);
  const isAnyLike = (type: ts.Type) => (type.flags & (ts.TypeFlags.Any | ts.TypeFlags.Unknown)) !== 0;
  // unknown 去掉 null、undefined 会变成 {}，看起来像没有字段的对象；any、unknown 原样留着，交给后面报“查不出漂移”
  const withoutNullish = (type: ts.Type) => (isAnyLike(type) ? type : checker.getNonNullableType(type));
  const isStringLike = (type: ts.Type) => membersOf(type).every(member => (member.flags & ts.TypeFlags.StringLike) !== 0);
  const isNumberLike = (type: ts.Type) => membersOf(type).every(member => (member.flags & ts.TypeFlags.NumberLike) !== 0);
  const isBooleanLike = (type: ts.Type) => membersOf(type).every(member => (member.flags & ts.TypeFlags.BooleanLike) !== 0);
  const show = (type: ts.Type) => checker.typeToString(type);

  const checkedEnumObjects = new Set<ts.Symbol>();
  const checkEnumObject = (symbol: ts.Symbol, item: ProtoEnum, where: string) => {
    if (checkedEnumObjects.has(symbol)) return;
    checkedEnumObjects.add(symbol);
    checkedEnums.add(item.fullName);
    const objectType = checker.getTypeOfSymbol(symbol);
    const actual = new Map<string, number | string>();
    for (const prop of checker.getPropertiesOfType(objectType)) {
      const value = checker.getTypeOfSymbol(prop);
      actual.set(prop.name, value.isNumberLiteral() ? value.value : show(value));
    }
    const expected = enumKeys(item);
    const actualText = JSON.stringify([...actual].sort());
    const expectedText = JSON.stringify([...expected].sort());
    if (actualText !== expectedText) {
      errors.push(
        `${where}：常量对象 ${symbol.name} 与 proto 枚举 ${item.fullName} 不一致，前端 ${actualText}，proto ${expectedText}`
      );
    }
  };

  const checkEnum = (type: ts.Type, item: ProtoEnum, mode: Mode, where: string) => {
    const values = new Set(item.values.values());
    const members = membersOf(type);
    // 枚举一律用数字：响应里只会是数字，请求也统一发数字，不写成员名
    const bad = members.filter(member => !member.isNumberLiteral() || !values.has(member.value));
    if (bad.length > 0) {
      errors.push(
        `${where}：枚举 ${item.fullName} 写成了 ${show(type)}，${bad.map(show).join("、")} 不是它的取值；枚举在 JSON 里是数字，请用对应的常量对象`
      );
      return;
    }
    const alias = type.aliasSymbol;
    if (alias && alias.flags & ts.SymbolFlags.Variable) {
      checkEnumObject(alias, item, where);
    } else {
      // 请求也一样：手写的 1 | 2 跟着 proto 改名、增删时没人发现
      errors.push(
        `${where}：枚举 ${item.fullName} 要用与 proto 同步的常量对象类型（export const X = {...} as const 与同名 type），现在是 ${show(type)}`
      );
    }
    if (mode === "response" && members.length !== values.size) {
      errors.push(`${where}：枚举 ${item.fullName} 少了取值，前端 ${show(type)}，proto ${[...values].join("、")}`);
    }
  };

  const checkValue = (type: ts.Type, protoType: string, mode: Mode, where: string) => {
    if (WELL_KNOWN_JSON.has(protoType)) {
      // Value 是任意 JSON；Struct 必须是对象，ListValue 必须是数组
      if (protoType === "google.protobuf.Value") return;
      const wantArray = protoType === "google.protobuf.ListValue";
      const ok =
        !isAnyLike(type) &&
        membersOf(type).every(
          member =>
            ((member.flags & ts.TypeFlags.Object) !== 0 || member.isIntersection()) && checker.isArrayType(member) === wantArray
        );
      if (!ok) {
        errors.push(
          `${where}：proto 是 ${protoType}，前端应为${wantArray ? "数组" : "对象类型（如 Record<string, unknown>）"}，现在是 ${show(type)}`
        );
      }
      return;
    }
    if (isAnyLike(type)) {
      errors.push(`${where}：类型是 ${show(type)}，查不出漂移；按 proto 的 ${protoType} 写出具体类型`);
      return;
    }
    if (SCALARS.has(protoType)) {
      let ok: boolean;
      let expected: string;
      if (protoType === "string" || protoType === "bytes") {
        ok = isStringLike(type);
        expected = "string";
      } else if (INT64_SCALARS.has(protoType)) {
        // 响应里一定是数字字符串；请求里数字和数字字符串都能解析
        ok =
          mode === "response"
            ? isStringLike(type)
            : membersOf(type).every(m => (m.flags & (ts.TypeFlags.StringLike | ts.TypeFlags.NumberLike)) !== 0);
        expected = mode === "response" ? "string（int64 是数字字符串）" : "string 或 number";
      } else if (protoType === "bool") {
        ok = isBooleanLike(type);
        expected = "boolean";
      } else {
        ok = isNumberLike(type);
        expected = "number";
      }
      if (!ok) errors.push(`${where}：proto 是 ${protoType}，前端应为 ${expected}，现在是 ${show(type)}`);
      return;
    }
    const item = schema.enums.get(protoType);
    if (item) {
      checkEnum(type, item, mode, where);
      return;
    }
    const message = schema.messages.get(protoType);
    if (!message) throw new Error(`schema 里没有 ${protoType}`);
    checkMessage(type, message, mode, where);
  };

  const checkField = (prop: ts.Symbol, field: ProtoField, mode: Mode, where: string) => {
    const declared = checker.getTypeOfSymbol(prop);
    const optional = (prop.flags & ts.SymbolFlags.Optional) !== 0 || membersOf(declared).some(isNullish);
    if (mode === "response" && field.omittedWhenUnset && !optional) {
      errors.push(`${where}：proto 里是 oneof 成员或 optional，未设置时响应里没有这个字段，前端要写成可选`);
    }
    if (mode === "request" && field.oneof && !optional) {
      errors.push(`${where}：proto 里是 oneof ${field.oneof} 的成员，同组成员一次只发一个，前端要写成可选`);
    }
    const type = withoutNullish(declared);
    if (field.map) {
      const index = checker.getIndexInfoOfType(type, ts.IndexKind.String);
      if (index) {
        checkValue(withoutNullish(index.type), field.map.value, mode, `${where}[键]`);
        return;
      }
      // 键收窄成固定几种的写法（Partial<Record<"a" | "b", V>>）：每个键的值都要对得上
      const props = type.flags & ts.TypeFlags.Object ? checker.getPropertiesOfType(type) : [];
      if (props.length === 0) {
        errors.push(`${where}：proto 是 map，前端应为 Record<string, …>，现在是 ${show(type)}`);
        return;
      }
      for (const prop of props) {
        checkValue(withoutNullish(checker.getTypeOfSymbol(prop)), field.map.value, mode, `${where}[键]`);
      }
      return;
    }
    if (field.repeated) {
      if (!checker.isArrayType(type)) {
        errors.push(`${where}：proto 是 repeated，前端应为数组，现在是 ${show(type)}`);
        return;
      }
      const element = checker.getTypeArguments(type as ts.TypeReference)[0];
      checkValue(withoutNullish(element), field.type, mode, `${where}[]`);
      return;
    }
    checkValue(type, field.type, mode, where);
  };

  function checkMessage(type: ts.Type, message: ProtoMessage, mode: Mode, where: string) {
    const key = `${message.fullName}|${mode}`;
    const seen = visited.get(type) ?? new Set<string>();
    if (seen.has(key)) return;
    seen.add(key);
    visited.set(type, seen);

    if (isAnyLike(type)) {
      errors.push(`${where}：类型是 ${show(type)}，查不出漂移；按 proto 的 ${message.fullName} 写出具体类型`);
      return;
    }
    const members = membersOf(type);
    if (members.length > 1) {
      for (const member of members) checkMessage(member, message, mode, where);
      return;
    }
    if (!(type.flags & ts.TypeFlags.Object) && !type.isIntersection()) {
      errors.push(`${where}：proto 是消息 ${message.fullName}，前端写成了 ${show(type)}`);
      return;
    }
    const index = checker.getIndexInfoOfType(type, ts.IndexKind.String);
    if (index && !(index.type.flags & ts.TypeFlags.Never)) {
      errors.push(`${where}：消息 ${message.fullName} 写成了带索引签名的 ${show(type)}，字段对不上；按 proto 逐个写出字段`);
      return;
    }
    const fields = new Map(message.fields.map(field => [field.name, field]));
    const props = new Map(checker.getPropertiesOfType(type).map(prop => [prop.name, prop]));
    for (const [name, prop] of props) {
      // ret_info 由 http.ts 统一检查
      if (name === "ret_info" && fields.get(name)?.type === "trpc.moox.common.RetInfo") continue;
      const field = fields.get(name);
      if (!field) {
        errors.push(`${where}.${name}：proto ${message.fullName} 没有这个字段`);
        continue;
      }
      checkField(prop, field, mode, `${where}.${name}`);
    }
    if (mode === "response") {
      for (const name of fields.keys()) {
        if (name === "ret_info" || props.has(name)) continue;
        errors.push(`${where}：前端少了 proto ${message.fullName} 的字段 ${name}`);
      }
    }
  }

  for (const site of calls) {
    const services = consoleMethods.get(site.service);
    const paths = services?.get(site.method);
    if (!paths || paths.length === 0) {
      errors.push(`${site.where}：服务目录里没有 ${site.service}/${site.method}`);
      continue;
    }
    const rpcs = [...new Set(paths)]
      .map(path => schema.services.get(path)?.get(site.method))
      .filter((rpc): rpc is ProtoRpc => rpc !== undefined);
    if (rpcs.length !== 1) {
      errors.push(
        `${site.where}：${site.service}/${site.method} 在 proto 里找到 ${rpcs.length} 个方法（服务 ${paths.join("、")}）`
      );
      continue;
    }
    const [rpc] = rpcs;
    const label = `${site.where} ${site.service}/${site.method}`;
    if (site.request) checkValue(site.request, rpc.request, "request", `${label} 请求`);
    if (site.argument && site.argument !== site.request) checkValue(site.argument, rpc.request, "request", `${label} 请求实参`);
    checkValue(site.response, rpc.response, "response", `${label} 响应`);
  }

  // 没在字段上用到的枚举常量对象（与 proto 枚举同名、带同名 type）也要和 proto 一致
  const enumsBySimpleName = new Map<string, ProtoEnum[]>();
  for (const item of schema.enums.values()) {
    const simple = item.fullName.slice(item.fullName.lastIndexOf(".") + 1);
    enumsBySimpleName.set(simple, [...(enumsBySimpleName.get(simple) ?? []), item]);
  }
  for (const sf of apiSources) {
    const fileSymbol = checker.getSymbolAtLocation(sf);
    for (const symbol of fileSymbol ? checker.getExportsOfModule(fileSymbol) : []) {
      if (!(symbol.flags & ts.SymbolFlags.Variable) || !(symbol.flags & ts.SymbolFlags.TypeAlias)) continue;
      const candidates = enumsBySimpleName.get(symbol.name) ?? [];
      const where = relative(input.displayRoot, sf.fileName);
      if (candidates.length !== 1) {
        errors.push(`${where}：常量对象 ${symbol.name} 在 proto 里找到 ${candidates.length} 个同名枚举`);
        continue;
      }
      checkEnumObject(symbol, candidates[0], where);
    }
  }

  return { errors: [...new Set(errors)], calls, checkedEnums };
}

// ========== 程序构建 ==========

function sourceFilesUnder(directory: string, pattern: RegExp): string[] {
  return readdirSync(directory, { withFileTypes: true }).flatMap(entry => {
    const path = resolve(directory, entry.name);
    if (entry.isDirectory()) return entry.name === "__tests__" ? [] : sourceFilesUnder(path, pattern);
    return pattern.test(entry.name) && !/\.(test|spec)\.ts$/.test(entry.name) ? [path] : [];
  });
}

/** 单文件组件里的 <script> 内容，作为同目录下的“<文件>.vue.ts”交给类型检查器（只用来解析调用目标）。 */
function vueScriptFiles(directory: string): Record<string, string> {
  const files: Record<string, string> = {};
  for (const path of sourceFilesUnder(directory, /\.vue$/)) {
    const scripts = [...readFileSync(path, "utf8").matchAll(/<script\b[^>]*>([\s\S]*?)<\/script>/g)].map(match => match[1]);
    if (scripts.length > 0) files[`${path}.ts`] = scripts.join("\n");
  }
  return files;
}

function createRepoProgram(rootFiles: string[], virtualFiles: Record<string, string> = {}): ts.Program {
  const configPath = resolve(WEB_ROOT, "tsconfig.json");
  const config = ts.readConfigFile(configPath, ts.sys.readFile);
  const parsed = ts.parseJsonConfigFileContent(config.config, ts.sys, WEB_ROOT);
  const host = withVirtualFiles(ts.createCompilerHost(parsed.options), virtualFiles);
  return ts.createProgram({
    rootNames: [...rootFiles, ...Object.keys(virtualFiles), resolve(SRC_ROOT, "vite-env.d.ts")],
    options: parsed.options,
    host
  });
}

function withVirtualFiles(host: ts.CompilerHost, files: Record<string, string>): ts.CompilerHost {
  const originalGetSourceFile = host.getSourceFile.bind(host);
  host.getSourceFile = (fileName, languageVersion, ...rest) =>
    fileName in files
      ? ts.createSourceFile(fileName, files[fileName], languageVersion, true)
      : originalGetSourceFile(fileName, languageVersion, ...rest);
  const originalFileExists = host.fileExists.bind(host);
  host.fileExists = fileName => fileName in files || originalFileExists(fileName);
  const originalReadFile = host.readFile.bind(host);
  host.readFile = fileName => files[fileName] ?? originalReadFile(fileName);
  const directories = new Set(
    Object.keys(files).flatMap(fileName => fileName.split("/").map((_, i, parts) => parts.slice(0, i).join("/")))
  );
  const originalDirectoryExists = host.directoryExists?.bind(host);
  host.directoryExists = directory => directories.has(directory) || (originalDirectoryExists?.(directory) ?? false);
  return host;
}

/** 内存里的小程序，给比对器自测用。 */
function createVirtualProgram(files: Record<string, string>): ts.Program {
  const options: ts.CompilerOptions = {
    target: ts.ScriptTarget.ESNext,
    module: ts.ModuleKind.ESNext,
    moduleResolution: ts.ModuleResolutionKind.Bundler,
    strict: true,
    noEmit: true,
    lib: ["lib.esnext.d.ts"]
  };
  const host = withVirtualFiles(ts.createCompilerHost(options), files);
  return ts.createProgram({ rootNames: Object.keys(files), options, host });
}

// ========== 用例 ==========

describe("前端请求、响应类型与 proto 对照", () => {
  it("每个控制台调用的请求、响应类型都与 proto 一致，src/api 以外不直接调用 call 或包装函数", () => {
    const apiFiles = sourceFilesUnder(API_ROOT, /\.ts$/);
    const consumerTs = sourceFilesUnder(SRC_ROOT, /\.ts$/).filter(file => !file.startsWith(`${API_ROOT}/`));
    const vueScripts = vueScriptFiles(SRC_ROOT);
    const program = createRepoProgram([...apiFiles, ...consumerTs], vueScripts);
    const schema = loadRepoProtoSchema();
    const result = checkApiContract({
      program,
      httpModulePath: HTTP_MODULE_PATH,
      apiFiles,
      consumerFiles: [...consumerTs, ...Object.keys(vueScripts)],
      schema,
      consoleMethods: loadConsoleMethods(),
      displayRoot: WEB_ROOT
    });
    expect(result.errors).toEqual([]);
    // 兜底：没认出的包装函数会让内层 call 的方法名不是字面量而报错；这里再防一手调用点整个没扫到
    expect(result.calls.length).toBeGreaterThan(150);
  });

  describe("比对器自测：三类漂移都能发现", () => {
    const proto = `
      syntax = "proto3";
      package demo;
      import "google/protobuf/struct.proto";
      enum Side {
        SIDE_UNSPECIFIED = 0;
        SIDE_BUY = 1;
        SIDE_SELL = 2;
      }
      message Item {
        string id = 1;
        int64 size = 2 [json_name = "size"];
        Side side = 3;
        optional string note = 4;
        map<string, int64> counts = 5;
        oneof detail {
          string text = 6;
        }
        google.protobuf.Struct extra = 7;
      }
      message GetReq { string id = 1; int64 since = 2; Side side = 3; oneof target { string name = 4; int64 ref = 5; } }
      message GetRsp { RetInfo ret_info = 1; repeated Item items = 2; Item first = 3; }
      message RetInfo { int32 code = 1; }
      service Demo {
        rpc Get(GetReq) returns (GetRsp) { option deprecated = false; }
      }
    `;
    const http = `export async function call<TReq extends object, TRsp>(service: string, method: string, req: TReq): Promise<TRsp> {
      return { service, method, req } as unknown as TRsp;
    }`;
    const goodTypes = `
      export const Side = { UNSPECIFIED: 0, BUY: 1, SELL: 2 } as const;
      export type Side = (typeof Side)[keyof typeof Side];
      export interface Item {
        id: string;
        size: string;
        side: Side;
        note?: string;
        counts: Record<string, string>;
        text?: string;
        extra: Record<string, unknown> | null;
      }
      export interface GetRsp { items: Item[]; first: Item | null; }
    `;
    const api = `
      import { call } from "./http";
      import type { GetRsp, Side } from "./types";
      export const callDemo = <Req extends object, Rsp>(method: string, req: Req) => call<Req, Rsp>("demo", method, req);
      export const get = (id: string) => callDemo<{ id: string; since?: number | string; side?: Side; name?: string; ref?: string }, GetRsp>("Get", { id });
    `;
    const schema = buildProtoSchema({ "demo.proto": proto });
    const consoleMethods: ConsoleMethods = new Map([["demo", new Map([["Get", ["demo.Demo"]]])]]);
    const run = (types: string, apiSource = api, consumers: Record<string, string> = {}) => {
      const apiFiles = { "/v/api/http.ts": http, "/v/api/types.ts": types, "/v/api/demo.ts": apiSource };
      return checkApiContract({
        program: createVirtualProgram({ ...apiFiles, ...consumers }),
        httpModulePath: "/v/api/http.ts",
        apiFiles: Object.keys(apiFiles),
        consumerFiles: Object.keys(consumers),
        schema,
        consoleMethods,
        displayRoot: "/v"
      });
    };

    it("与 proto 一致时没有报错，经包装函数的调用也能识别", () => {
      const result = run(goodTypes);
      expect(result.errors).toEqual([]);
      expect(result.calls.map(site => `${site.service}/${site.method}`)).toEqual(["demo/Get"]);
      expect([...result.checkedEnums]).toEqual(["demo.Side"]);
    });

    it("int64 写成 number 会被发现（数组元素与 map 值里也一样）", () => {
      expect(run(goodTypes.replace("size: string;", "size: number;")).errors).toEqual([
        "api/demo.ts:5 demo/Get 响应.items[].size：proto 是 int64，前端应为 string（int64 是数字字符串），现在是 number"
      ]);
      expect(run(goodTypes.replace("counts: Record<string, string>", "counts: Record<string, number>")).errors).toEqual([
        "api/demo.ts:5 demo/Get 响应.items[].counts[键]：proto 是 int64，前端应为 string（int64 是数字字符串），现在是 number"
      ]);
    });

    it("枚举改名、增删取值、写成裸 number 都会被发现", () => {
      const renamed = run(goodTypes.replace("BUY: 1", "LONG: 1")).errors;
      expect(renamed).toHaveLength(1);
      expect(renamed[0]).toContain("常量对象 Side 与 proto 枚举 demo.Side 不一致");
      const renamedInProto = checkApiContract({
        program: createVirtualProgram({ "/v/api/http.ts": http, "/v/api/types.ts": goodTypes, "/v/api/demo.ts": api }),
        httpModulePath: "/v/api/http.ts",
        apiFiles: ["/v/api/http.ts", "/v/api/types.ts", "/v/api/demo.ts"],
        schema: buildProtoSchema({ "demo.proto": proto.replace("SIDE_SELL = 2", "SIDE_SHORT = 2") }),
        consoleMethods,
        displayRoot: "/v"
      }).errors;
      expect(renamedInProto.some(error => error.includes("常量对象 Side 与 proto 枚举 demo.Side 不一致"))).toBe(true);
      expect(run(goodTypes.replace("side: Side;", "side: number;")).errors.join("\n")).toContain("枚举 demo.Side 写成了 number");
      expect(run(goodTypes.replace("SELL: 2 }", "SELL: 2, HOLD: 3 }")).errors.join("\n")).toContain("不一致");
      // 请求里的枚举也只能发数字，不写成员名
      expect(run(goodTypes, api.replace("side?: Side", 'side?: Side | "SIDE_SELL"')).errors.join("\n")).toContain(
        '"SIDE_SELL" 不是它的取值'
      );
    });

    it("响应字段增删都会被发现，请求多出 proto 没有的字段也会被发现", () => {
      expect(run(goodTypes.replace("id: string;", "")).errors).toEqual([
        "api/demo.ts:5 demo/Get 响应.items[]：前端少了 proto demo.Item 的字段 id"
      ]);
      expect(run(goodTypes.replace("id: string;", "id: string;\n        owner: string;")).errors).toEqual([
        "api/demo.ts:5 demo/Get 响应.items[].owner：proto demo.Item 没有这个字段"
      ]);
      expect(run(goodTypes, api.replace("side?: Side", "owner?: string; side?: Side")).errors).toEqual([
        "api/demo.ts:5 demo/Get 请求.owner：proto demo.GetReq 没有这个字段"
      ]);
    });

    it("oneof 与 optional 字段必须可选，any 与索引签名查不出漂移也算错", () => {
      expect(run(goodTypes.replace("note?: string;", "note: string;")).errors.join("\n")).toContain("前端要写成可选");
      expect(run(goodTypes.replace("first: Item | null;", "first: any;")).errors.join("\n")).toContain("查不出漂移");
      expect(run(goodTypes.replace("first: Item | null;", "first?: unknown;")).errors.join("\n")).toContain("查不出漂移");
      expect(run(goodTypes.replace("first: Item | null;", "first: Record<string, string>;")).errors.join("\n")).toContain(
        "带索引签名"
      );
    });

    it("请求里的 oneof 成员必须可选，枚举必须引用常量对象，Struct 必须是对象", () => {
      expect(run(goodTypes, api.replace("name?: string", "name: string")).errors.join("\n")).toContain(
        "请求.name：proto 里是 oneof target 的成员"
      );
      expect(run(goodTypes, api.replace("side?: Side", "side?: 1 | 2")).errors.join("\n")).toContain(
        "请求.side：枚举 demo.Side 要用与 proto 同步的常量对象类型"
      );
      expect(run(goodTypes.replace("extra: Record<string, unknown> | null", "extra: string | null")).errors).toEqual([
        "api/demo.ts:5 demo/Get 响应.items[].extra：proto 是 google.protobuf.Struct，前端应为对象类型（如 Record<string, unknown>），现在是 string"
      ]);
    });

    it("请求实参比声明的请求类型多带字段也会被发现", () => {
      const wider = api.replace(
        'callDemo<{ id: string; since?: number | string; side?: Side; name?: string; ref?: string }, GetRsp>("Get", { id })',
        '{ const req = { id, owner: "x" }; return callDemo<{ id: string }, GetRsp>("Get", req); }'
      );
      expect(run(goodTypes, wider).errors).toEqual(["api/demo.ts:5 demo/Get 请求实参.owner：proto demo.GetReq 没有这个字段"]);
    });

    it("src/api 以外调用 call 或包装函数都会被发现，不管哪种导入方式", () => {
      const consumers = {
        "/v/api/index.ts": 'export { call } from "./http";\nexport * as demo from "./demo";',
        "/v/views/named.ts": 'import { call } from "../api/http";\nexport const a = () => call("demo", "Get", {});',
        "/v/views/namespace.ts": 'import * as http from "../api/http";\nexport const b = () => http.call("demo", "Get", {});',
        "/v/views/reexport.ts": 'import { call as c } from "../api/index";\nexport const d = () => c("demo", "Get", {});',
        "/v/views/wrapper.ts": 'import { demo } from "../api/index";\nexport const e = () => demo.callDemo("Get", {});',
        "/v/views/ok.ts": 'import { get } from "../api/demo";\nexport const f = () => get("x");'
      };
      const errors = run(goodTypes, api, consumers).errors;
      expect(errors.map(error => error.slice(0, error.indexOf("："))).sort()).toEqual([
        "views/named.ts:2",
        "views/namespace.ts:2",
        "views/reexport.ts:2",
        "views/wrapper.ts:2"
      ]);
    });

    it("方法名不是字面量、或服务目录里没有的方法会报错", () => {
      const dynamic = api.replace('("Get", { id })', "(id, { id })");
      expect(run(goodTypes, dynamic).errors.join("\n")).toContain("要写成字面量");
      expect(run(goodTypes, api.replace('"Get"', '"Put"')).errors.join("\n")).toContain("服务目录里没有 demo/Put");
    });

    it("proto 解析器遇到嵌套 message 报错，跳过 option、reserved 与字段选项", () => {
      expect(() => parseProtoFile("message A { message B {} }")).toThrow("嵌套");
      const raw = parseProtoFile(`
        message A { reserved 2; reserved "x"; option (o) = { a: 1 }; repeated string b = 1 [(v) = { c: "}" }]; }
      `);
      expect(raw.messages[0].fields.map(field => field.name)).toEqual(["b"]);
    });
  });
});
