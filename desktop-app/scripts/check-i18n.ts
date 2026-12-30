// Run with bun run check:i18n. This checks literal call sites, including calls
// inside macros. Dynamic keys are checked by label() and the Rust tests.
import { readFileSync } from "node:fs";
import { join } from "node:path";

const root = join(import.meta.dir, "..");
const read = (file: string) => readFileSync(join(root, file), "utf8");
const en = Bun.YAML.parse(read("locales/app.yml")) as Record<string, { en: string }>;
const zh = Bun.YAML.parse(read("locales/zh-CN.yml")) as Record<string, string>;
const errors: string[] = [];
let calls = 0;
let exceptions = 0;

function parameters(value: string) {
  return [...new Set(Array.from(value.matchAll(/%\{([^}]+)\}/g), m => m[1]!))].sort().join(",");
}

for (const key of new Set([...Object.keys(en), ...Object.keys(zh)])) {
  if (key === "_version") continue;
  if (!en[key]?.en?.trim() || !zh[key]?.trim()) {
    errors.push(key + " lacks an English or Chinese translation");
  } else if (parameters(en[key].en) !== parameters(zh[key])) {
    errors.push(key + " has different English and Chinese parameters");
  }
}

// The search aliases, input commands and Go notification envelope are data.
// Keep exceptions bound to those fields instead of ignoring entire files.
function intentional(file: string, source: string, index: number, literal: string) {
  const line = source.slice(source.lastIndexOf("\n", index) + 1, index);
  switch (file) {
    case "src/app/deerflow_settings/presentation.rs":
      return index > source.indexOf("const SEARCH_TARGETS:") &&
        index < source.indexOf("pub(in crate::app) struct SearchTarget") &&
        (/keywords:\s*$/.test(line) || /,\s*\w+,\s*$/.test(source.slice(index - 100, index)));
    case "src/app/command_palette.rs":
      return line.includes("search_text:") && literal === '"{} {detail} 团队 任务 team task"';
    case "src/app/deerflow_tasks/foreground.rs":
      return line.includes("matches!(prompt,") && /^"(继续|继续执行|恢复执行)"$/.test(literal);
    case "src/app/schedules.rs":
      return index > source.indexOf("fn schedule_delivery_body(") &&
        /^"(定时任务（手动运行）|定时任务|已完成|需要处理|已跳过|结果未知|已取消|（本次执行没有文字结果）|会话：\{\})"$/.test(literal);
    case "crates/waku-protocol/src/i18n.rs":
      return literal === '"简体中文"' || literal === '"日本語"';
    default:
      return false;
  }
}

// Consume comments, raw/escaped strings and characters before delimiters.
// Skip test items by balanced braces, including modules in the middle of a file.
const token = /\/\/[^\n]*|\/\*[\s\S]*?\*\/|(?:b|c)?r(#{0,255})"[\s\S]*?"\1|"(?:[^"\\]|\\[\s\S])*"|'(?:\\(?:u\{[^}]*\}|x\w{2}|.)|[^\\'\n])'|#\s*\[\s*(?:cfg\(\s*test\s*\)|(?:\w+::)?test|test_case)\s*\]|[{}();[\]]|\b(?:tr_cow!|tr!|rust_i18n::t!|i18n::label|i18n::translate|ConnectionIssue|localized_placeholder)\s*\(|,\s*[a-zA-Z_]\w*\s*=(?!=)/gu;

type Call = { depth: number; name: string; key?: string; args: string[]; index: number };
function check(file: string) {
  const source = read(file);
  const at = (index: number) => file + ":" + source.slice(0, index).split("\n").length;
  let depth = 0;
  let skip: number | undefined;
  const stack: Call[] = [];
  for (const hit of source.matchAll(token)) {
    const [text] = hit;
    const index = hit.index!;
    if (text.startsWith("/") || text.startsWith("'")) continue;
    if (text.startsWith("#")) {
      skip ??= depth;
      continue;
    }
    const call = stack.at(-1);
    if (text.endsWith("(") || text === "{" || text === "[") {
      depth++;
      if (text.length > 1 && skip === undefined) {
        stack.push({ depth, name: text, index: index + text.length, args: [] });
      }
    } else if (text === ")" || text === "}" || text === "]") {
      if (call && call.depth === depth) {
        stack.pop();
        if (call.key) {
          calls++;
          const entry = en[call.key]?.en;
          if (!entry || parameters(entry) !== call.args.sort().join(",")) {
            errors.push(at(call.index) + " " + call.name + call.key + ") expects [" +
              (entry ? parameters(entry) : "unknown key") + "] but got [" + call.args + "]");
          }
        }
      }
      depth--;
    }
    if (skip !== undefined) {
      if (depth === skip && (text === ";" || text === "}")) skip = undefined;
      continue;
    }
    if (text.includes('"') && /\p{Script=Han}/u.test(text)) {
      if (intentional(file, source, index, text)) exceptions++;
      else errors.push(at(index) + " unlocalized string " + text.slice(0, 100));
    }
    if (call?.depth !== depth) continue;
    if (text.startsWith('"') && !source.slice(call.index, index).trim()) {
      call.key = text.slice(1, -1);
    } else if (text.startsWith(",")) {
      const param = text.slice(1, -1).trim();
      if (param !== "locale") call.args.push(param);
    }
  }
  if (depth !== 0 || stack.length || skip !== undefined) errors.push(file + " has unbalanced tokens");
}

for (const pattern of ["src/**/*.rs", "crates/waku-*/src/**/*.rs"]) {
  for (const path of new Bun.Glob(pattern).scanSync({ cwd: root })) {
    const file = path.replaceAll("\\", "/");
    if (!/(?:\/tests?\/|(?:^|\/|_)tests?\.rs$)/.test(file)) check(file);
  }
}
if (!calls) throw new Error("No Rust translation calls found");
console.log("Checked %d literal calls and %d intentional CJK strings.", calls, exceptions);
if (errors.length) {
  console.error(errors.join("\n"));
  process.exitCode = 1;
}
