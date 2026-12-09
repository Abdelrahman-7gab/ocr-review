#!/usr/bin/env node
// upstream-check.mjs: when an Open Code Review release changes a file this
// skill copies (prompts, tools.json) or ports (the Go code native.py follows),
// open one GitHub issue for that release with the diffs and a porting checklist.
//
// Runs daily from .github/workflows/upstream-check.yml. No dependencies; needs git.
// The pin is PINNED in native.py, so bumping it there is all the check needs.
//
// Env:
//   GH_TOKEN      token that reads public repos and writes issues in ISSUE_REPO
//   ISSUE_REPO    owner/repo for the issues (default Abdelrahman-7gab/ocr-review)
//   UPSTREAM_DIR  a clone of the upstream repo with tags (the workflow makes one)
//   DRY_RUN=1     print the issue instead of opening it
//   PIN=sha       pretend we are pinned here;  RELEASE=vX.Y.Z  pretend this is the newest release
import { readFileSync, readdirSync } from "node:fs";
import { execFileSync } from "node:child_process";

const ROOT = new URL("..", import.meta.url);
const TOKEN = process.env.GH_TOKEN || process.env.GITHUB_TOKEN;
const ISSUE_REPO = process.env.ISSUE_REPO || "Abdelrahman-7gab/ocr-review";
const DIR = process.env.UPSTREAM_DIR;
const DRY = !!process.env.DRY_RUN;
const LABEL = "upstream-update";
const MAX_BODY = 62000; // GitHub's limit is 65536
const cfg = JSON.parse(readFileSync(new URL(".github/upstream.json", ROOT), "utf8"));
if (!DIR) throw new Error("set UPSTREAM_DIR to a clone of " + cfg.repo);

const native = readFileSync(new URL("native.py", ROOT), "utf8");
const PIN = process.env.PIN || native.match(/^PINNED\s*=\s*"([0-9a-f]+)"/m)?.[1];
if (!PIN) throw new Error('no PINNED = "<sha>" line in native.py');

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

// ---------- what we follow ----------
// upstream path -> how we use it ("copied verbatim to prompts/x" or "ported in native.py")
function watched() {
  const m = new Map();
  for (const f of readdirSync(new URL("prompts/", ROOT))) {
    if (f.endsWith(".md")) m.set(`${cfg.promptsDir}/${f}`, `copied verbatim to \`prompts/${f}\``);
  }
  for (const [ours, theirs] of Object.entries(cfg.copied || {})) m.set(theirs, `copied verbatim to \`${ours}\``);
  for (const p of cfg.ported) if (!m.has(p)) m.set(p, "ported in `native.py`");
  return m;
}

// ---------- issue text ----------
const details = (summary, inner) => `<details><summary>${summary}</summary>\n\n${inner}\n\n</details>`;
const fence = (s) => "````diff\n" + s.replace(/\n?$/, "\n") + "````";
function capped(blocks, limit) {
  let out = "", cut = 0;
  for (const b of blocks) {
    if (out.length + b.length > limit) { cut++; continue; }
    out += b + "\n\n";
  }
  return cut ? out + `_${cut} more left out to fit; see the compare link._\n` : out;
}

async function main() {
  const releases = (await gh(`repos/${cfg.repo}/releases?per_page=50`)).filter((r) => !r.draft && !r.prerelease);
  const newest = releases.find((r) => r.tag_name === process.env.RELEASE) || releases[0];
  if (!newest) throw new Error("no upstream releases");
  const tag = newest.tag_name;
  const pin = git("rev-parse", "--verify", `${PIN}^{commit}`).trim();
  if (contains(tag, pin)) { console.log(`✓ pinned ${PIN} already includes ${tag}`); return; }

  const w = watched();
  const paths = [...w.keys()];
  const stat = git("diff", "--numstat", "--find-renames", pin, tag, "--", ...paths).trim();
  if (!stat) { console.log(`✓ ${tag}: none of the ${paths.length} files we follow changed since ${PIN}`); return; }
  const changed = stat.split("\n").map((l) => { const [a, d, f] = l.split("\t"); return { f, a, d }; });
  const prompts = changed.filter((c) => w.get(c.f)?.startsWith("copied"));
  const code = changed.filter((c) => !w.get(c.f)?.startsWith("copied"));
  const commits = git("log", "--format=%H%x09%s", `${pin}..${tag}`, "--", ...paths).trim().split("\n").filter(Boolean);
  const total = git("rev-list", "--count", `${pin}..${tag}`).trim();
  const inRange = releases.filter((r) => contains(r.tag_name, tag) && !contains(r.tag_name, pin));
  const compare = `https://github.com/${cfg.repo}/compare/${PIN}...${tag}`;
  const link = (c) => `[\`${c.f}\`](https://github.com/${cfg.repo}/blob/${tag}/${c.f})`;
  const row = (c) => `| ${link(c)} | +${c.a} −${c.d} | ${w.get(c.f) || "(renamed)"} |`;
  const patch = (c) => `#### \`${c.f}\`\n\n` + fence(git("diff", "--find-renames", pin, tag, "--", c.f));

  const b = [];
  b.push(`Open Code Review **[${tag}](${newest.html_url})** (${newest.published_at.slice(0, 10)}) changes **${changed.length}** of the ${paths.length} upstream files this skill copies or ports. We are pinned at **\`${PIN}\`** (\`PINNED\` in \`native.py\`).`, "");
  b.push("| | |", "|---|---|",
    `| Upstream commits since the pin | ${total} ([compare](${compare})), ${commits.length} touch our files |`,
    `| Releases in between | ${inRange.map((r) => r.tag_name).reverse().join(", ") || tag} |`,
    `| Prompts / tool definitions changed | ${prompts.length} |`, `| Ported Go files changed | ${code.length} |`, "");
  b.push("## Changed files", "", "| Upstream file | Lines | How we use it |", "|---|---|---|", ...changed.map(row), "");
  b.push("## Checklist",
    "- [ ] Copy each changed prompt / `tools.json` over ours verbatim (diffs below)",
    "- [ ] Port each changed Go file into the `native.py` function that names it; tests-only or provider-only changes need nothing",
    "- [ ] If `delegate_cmd.go` or `model/preview.go` changed: check `ocr delegate preview` / `ocr delegate rule` output still parses (`schema_version`), with the new CLI: `npm install -g @alibaba-group/open-code-review@" + tag.replace(/^v/, "") + "`",
    `- [ ] Set \`PINNED = "<sha of ${tag}>"\` and the commit in \`native.py\`'s docstring`,
    "- [ ] Run a real review (`ocr-review` on a small branch) end to end",
    "- [ ] Update README's \"What differs from OCR\" if anything there changed; commit, push, close this issue", "");
  b.push(`## Commits that touch our files (${commits.length})`,
    details("Show", commits.slice().reverse().map((l) => { const [sha, s] = l.split("\t"); return `- [\`${sha.slice(0, 7)}\`](https://github.com/${cfg.repo}/commit/${sha}) ${s}`; }).join("\n")), "");
  if (prompts.length) b.push("## Prompt and tool-definition diffs", details(`${prompts.length} file(s)`, capped(prompts.map(patch), 24000)), "");
  if (code.length) b.push("## Go diffs", details(`${code.length} file(s)`, capped(code.map(patch), 24000)), "");
  b.push("## Release notes", details(`${inRange.length} release(s)`, capped(inRange.map((r) => `### [${r.tag_name}](${r.html_url})\n\n${(r.body || "_No notes._").trim()}`), 6000)));

  const title = `Port Open Code Review ${tag}: ${changed.length} followed file(s) changed since ${PIN}`;
  let body = b.join("\n") + "\n\n<sub>Opened by `.github/upstream-check.mjs` (daily). A newer release gets its own issue and closes this one.</sub>";
  if (body.length > MAX_BODY) body = body.slice(0, MAX_BODY) + "\n\n… cut to fit GitHub's size limit.";
  if (DRY) { console.log(`=== ${title} ===\n${body}`); return; }

  await gh(`repos/${ISSUE_REPO}/labels`, { method: "POST", body: JSON.stringify({ name: LABEL, color: "1d76db", description: "Upstream Open Code Review changed files we copy or port" }) }).catch((e) => { if (e.status !== 422) throw e; });
  const issues = await gh(`repos/${ISSUE_REPO}/issues?labels=${LABEL}&state=all&per_page=100`);
  // One issue per release: same tag already reported (open or closed) -> nothing to do.
  const dup = issues.find((i) => i.title.startsWith(`Port Open Code Review ${tag}:`));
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
