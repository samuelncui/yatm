import assert from "node:assert/strict";
import test from "node:test";
import { mismatchedArguments, untranslated, withoutTimestamp } from "./check-messages.mjs";

const header = 'msgid ""\nmsgstr ""\n"POT-Creation-Date: 2026-01-01 00:00+0000\\n"\n"Language: zh-CN\\n"';

test("reports empty translations and ignores the header", () => {
  const po = `${header}\n\nmsgid "Save"\nmsgstr "保存"\n\nmsgctxt "x"\nmsgid "Scan"\nmsgstr ""\n\nmsgid ""\n"Long "\n"text"\nmsgstr ""`;
  assert.deepEqual(untranslated(po), ["Scan", "Long text"]);
});

test("the creation timestamp is not content", () => {
  assert.equal(withoutTimestamp(header), 'msgid ""\nmsgstr ""\n"Language: zh-CN\\n"');
});

test("reports translations that flatten a plural or drop an argument", () => {
  const po = [
    header,
    'msgid "{count, plural, one {# item} other {# items}}"\nmsgstr "{count, plural, other {# 项}}"',
    'msgid "{count, plural, one {Delete # file.} other {Delete # files.}}"\nmsgstr "删除 # 个文件。"',
    'msgid "{name} saved"\nmsgstr "已保存"',
    'msgid "Version #{number}"\nmsgstr "版本 #{number}"',
    'msgid "Later"\nmsgstr ""',
  ].join("\n\n");
  assert.deepEqual(mismatchedArguments(po), ["{count, plural, one {Delete # file.} other {Delete # files.}}", "{name} saved"]);
});

test("branch keys and single-word bodies are not arguments", () => {
  const po = [
    header,
    'msgid "{count, plural, one {file} other {files}}"\nmsgstr "{count, plural, other {个文件}}"',
    'msgid "{count, plural, one {Records {name} as # file} other {Records {name} as # files}}"\nmsgstr "将 {name} 记为 # 个文件"',
    'msgid "{kind, select, tape {tape} other {Media {name}}}"\nmsgstr "{kind, select, tape {磁带} other {介质 {name}}}"',
  ].join("\n\n");
  assert.deepEqual(mismatchedArguments(po), ["{count, plural, one {Records {name} as # file} other {Records {name} as # files}}"]);
});
