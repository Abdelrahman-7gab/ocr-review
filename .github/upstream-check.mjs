#!/usr/bin/env node
// upstream-check.mjs: when Open Code Review publishes a release newer than the one go.mod
// pins, build that release with our bridge (./build.sh --force --test in a scratch copy)
// and open one GitHub issue for it: whether the bump is clean, the build log if not, the
// diffs of the OCR files the bridge depends on, and what changes review behaviour.
//
// Runs daily from .github/workflows/upstream-check.yml. Needs git and go; no npm packages.
//
// Env:
//   GH_TOKEN      token that reads public repos and writes issues in ISSUE_REPO
//   ISSUE_REPO    owner/repo for the issues (default Abdelrahman-7gab/ocr-review)
//   UPSTREAM_DIR  a clone of the upstream repo with tags (the workflow makes one)
//   DRY_RUN=1     print the issue instead of opening it
//   PIN=vX.Y.Z    pretend go.mod pins this;  RELEASE=vX.Y.Z  pretend this is the newest release
//   SKIP_BUILD=1  do not build (the issue says so)
import { readFileSync, mkdtempSync, cpSync, rmSync } from "node:fs";
import { execFileSync, spawn } from "node:child_process";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { fileURLToPath } from "node:url";

const ROOT = fileURLToPath(new URL("..", import.meta.url));
const TOKEN = process.env.GH_TOKEN || process.env.GITHUB_TOKEN;
const ISSUE_REPO = process.env.ISSUE_REPO || "Abdelrahman-7gab/ocr-review";
const DIR = process.env.UPSTREAM_DIR;
const DRY = !!process.env.DRY_RUN;
const LABEL = "upstream-update";
const MAX_BODY = 62000; // GitHub's limit is 65536
const cfg = JSON.parse(readFileSync(join(ROOT, ".github/upstream.json"), "utf8"));
if (!DIR) throw new Error("set UPSTREAM_DIR to a clone of " + cfg.repo);

const gomod = readFileSync(join(ROOT, "go.mod"), "utf8");
const esc = cfg.module.replace(/[.*+?^${}()|[\]\\]/g, "\\$&");
const PIN = process.env.PIN || gomod.match(new RegExp(`^\\s*${esc}\\s+(v\\S+)`, "m"))?.[1];
if (!PIN) throw new Error(`go.mod does not require ${cfg.module}`);

// ---------- GitHub API ----------
async function gh(path, opts = {}) {
  const r = await fetch(`https://api.github.com/${path}`, {
    ...opts,
    headers: {
      Accept: "application/vnd.github+json",
      "X-GitHub-Api-Version": "2022-11-28",
      "User-Agent": "ocr-review-upstream-check",
      ...(TOKEN ? { Authorization: `Bearer ${TOKEN}` } : {}),
      ...(opts.body ? { "Content-Type": "application/json" } : {}),
    },
  });
  if (!r.ok) {
    const err = new Error(`${opts.method || "GET"} ${path}: ${r.status} ${(await r.text()).slice(0, 200)}`);
    err.status = r.status;
    throw err;
  }
  return r.status === 204 ? null : r.json();
}
const git = (...args) => execFileSync("git", ["-C", DIR, ...args], { encoding: "utf8", maxBuffer: 64 << 20 });
const contains = (ancestor, ref) => {
  try { git("merge-base", "--is-ancestor", ancestor, ref); return true; } catch { return false; }
};

// ---------- the build ----------
// In a scratch copy, so a local run never touches this checkout's go.mod.
// Async on purpose: a blocking build stops Node from retiring its idle connection to GitHub, and
// a later request that reuses it just as GitHub closes it (about a minute in) crashes the check.
async function tryBuild(tag) {
  if (process.env.SKIP_BUILD) return { ok: null, log: "build skipped (SKIP_BUILD)" };
  const work = mkdtempSync(join(tmpdir(), "ocr-review-bump-"));
  try {
    cpSync(ROOT, work, { recursive: true, filter: (p) => !/[/\\](\.git|bin)$/.test(p) });
    const child = spawn("bash", ["-c", `set -o pipefail; { go get ${cfg.module}@${tag} && go mod tidy && ./build.sh --force --test; } 2>&1`],
      { cwd: work, stdio: ["ignore", "pipe", "inherit"] });
    let log = "";
    child.stdout.setEncoding("utf8").on("data", (d) => { log += d; });
    const status = await new Promise((resolve, reject) => child.on("error", reject).on("close", resolve));
    return { ok: status === 0, log };
  } finally {
    rmSync(work, { recursive: true, force: true });
  }
}

// ---------- issue text ----------
const details = (summary, inner) => `<details><summary>${summary}</summary>\n\n${inner}\n\n</details>`;
const fence = (s, lang = "diff") => "````" + lang + "\n" + s.replace(/\n?$/, "\n") + "````";
function capped(blocks, limit) {
  let out = "", cut = 0;
  for (const b of blocks) {
    if (out.length + b.length > limit) { cut++; continue; }
    out += b + "\n\n";
  }
  return cut ? out + `_${cut} more left out to fit; see the compare link._\n` : out;
}
const numstat = (from, to, paths) => {
  const s = git("diff", "--numstat", "--find-renames", from, to, "--", ...paths).trim();
  return s ? s.split("\n").map((l) => { const [a, d, f] = l.split("\t"); return { f, a, d }; }) : [];
};

async function main() {
  const releases = (await gh(`repos/${cfg.repo}/releases?per_page=50`)).filter((r) => !r.draft && !r.prerelease);
  const newest = releases.find((r) => r.tag_name === process.env.RELEASE) || releases[0];
  if (!newest) throw new Error("no upstream releases");
  const tag = newest.tag_name;
  const pin = git("rev-parse", "--verify", `${PIN}^{commit}`).trim();
  if (contains(tag, pin)) { console.log(`✓ go.mod pins ${PIN}, which already includes ${tag}`); return; }

  const build = await tryBuild(tag);
  const bridge = numstat(pin, tag, cfg.bridge);
  const info = numstat(pin, tag, cfg.informational).filter((c) => !c.f.endsWith("_test.go"));
  const total = git("rev-list", "--count", `${pin}..${tag}`).trim();
  const inRange = releases.filter((r) => contains(r.tag_name, tag) && !contains(r.tag_name, pin));
  const compare = `https://github.com/${cfg.repo}/compare/${PIN}...${tag}`;
  const link = (c) => `[\`${c.f}\`](https://github.com/${cfg.repo}/blob/${tag}/${c.f})`;
  const row = (c) => `| ${link(c)} | +${c.a} −${c.d} |`;
  const patch = (c) => `#### \`${c.f}\`\n\n` + fence(git("diff", "--find-renames", pin, tag, "--", c.f));
  const verdict = build.ok === true ? "✅ builds and passes the bridge tests"
    : build.ok === false ? "❌ does not build or the bridge tests fail" : "⚪ was not built";

  const b = [];
  b.push(`Open Code Review **[${tag}](${newest.html_url})** (${newest.published_at.slice(0, 10)}) is out; \`go.mod\` pins **\`${PIN}\`**. With our bridge it **${verdict}**.`, "");
  b.push("| | |", "|---|---|",
    `| Upstream commits since the pin | ${total} ([compare](${compare})) |`,
    `| Releases in between | ${inRange.map((r) => r.tag_name).reverse().join(", ") || tag} |`,
    `| Files the bridge depends on that changed | ${bridge.length} |`,
    `| Review-behaviour files that changed (no work needed) | ${info.length} |`, "");
  b.push("## Checklist",
    `- [ ] \`go get ${cfg.module}@${tag} && go mod tidy && ./build.sh --force --test\``,
    build.ok === false ? "- [ ] Fix the build: the log below names what moved; adjust `bridge/bridge.go` or the `route` lines in `build.sh`" : "- [ ] Nothing to fix if it built clean in CI",
    "- [ ] Run a real review (`ocr-review` on a small branch) end to end",
    "- [ ] Update README's \"What differs from OCR\" if anything there changed; commit, push, close this issue", "");
  if (build.ok === false) b.push("## Build log (end)", fence(build.log.slice(-8000), "text"), "");
  if (bridge.length) {
    b.push("## Files the bridge depends on", "", "| Upstream file | Lines |", "|---|---|", ...bridge.map(row), "",
      details(`Diffs (${bridge.length})`, capped(bridge.map(patch), 24000)), "");
  }
  if (info.length) {
    b.push("## Review behaviour that changes with the bump",
      "Prompts, tool definitions and the review pipeline: they ship with the new version, nothing to port.", "",
      details(`${info.length} file(s)`, ["| Upstream file | Lines |", "|---|---|", ...info.map(row)].join("\n")), "");
  }
  b.push("## Release notes", details(`${inRange.length} release(s)`, capped(inRange.map((r) => `### [${r.tag_name}](${r.html_url})\n\n${(r.body || "_No notes._").trim()}`), 6000)));

  const title = `Bump Open Code Review to ${tag} (${build.ok === true ? "builds clean" : build.ok === false ? "build fails" : "not built"})`;
  let body = b.join("\n") + "\n\n<sub>Opened by `.github/upstream-check.mjs` (daily). A newer release gets its own issue and closes this one.</sub>";
  if (body.length > MAX_BODY) body = body.slice(0, MAX_BODY) + "\n\n… cut to fit GitHub's size limit.";
  if (DRY) { console.log(`=== ${title} ===\n${body}`); return; }

  await gh(`repos/${ISSUE_REPO}/labels`, { method: "POST", body: JSON.stringify({ name: LABEL, color: "1d76db", description: "A newer Open Code Review release to build against" }) }).catch((e) => { if (e.status !== 422) throw e; });
  const issues = await gh(`repos/${ISSUE_REPO}/issues?labels=${LABEL}&state=all&per_page=100`);
  // One issue per release: same tag already reported (open or closed) -> nothing to do.
  // The old title ("Port Open Code Review vX: ...") counts too, so the switch reports nothing twice.
  const dup = issues.find((i) => i.title.startsWith(`Bump Open Code Review to ${tag} `) || i.title.startsWith(`Port Open Code Review ${tag}:`));
  if (dup) { console.log(`• ${tag}: already reported in #${dup.number}`); return; }
  const created = await gh(`repos/${ISSUE_REPO}/issues`, { method: "POST", body: JSON.stringify({ title, body, labels: [LABEL] }) });
  console.log(`+ opened #${created.number} ${created.html_url}`);
  for (const old of issues.filter((i) => i.state === "open")) {
    await gh(`repos/${ISSUE_REPO}/issues/${old.number}/comments`, { method: "POST", body: JSON.stringify({ body: `Superseded by #${created.number}, which covers this release too.` }) });
    await gh(`repos/${ISSUE_REPO}/issues/${old.number}`, { method: "PATCH", body: JSON.stringify({ state: "closed", state_reason: "not_planned" }) });
    console.log(`  closed #${old.number} (superseded)`);
  }
}

await main();
