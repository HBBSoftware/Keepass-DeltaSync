#!/usr/bin/env python3
"""Collect DeltaSync download counters and render a private dashboard page.

The three registries we publish to are not equally open about numbers:

    ghcr.io         per-version counts, but ONLY in the package page's HTML. The
                    page's own total is useless: past 1000 it reads "1.63K".
                    The packages API needs a read:packages token; scraping does
                    not, so scraping is what we do.
    Docker Hub      pull_count straight out of a public JSON API.
    GitLab registry nothing at all — its registry/repositories API has no field
                    for it. Not a gap we can fill, so it is simply absent here.

GitHub release assets are counted too: that is where the Android APKs live, and
they are the only figure that maps to a person rather than a machine.

History lives on the website itself, not in git. Each run fetches the previous
stats.json over HTTPS, appends today's row and writes the file back; the deploy
step uploads it. That keeps the series going without a push token, and makes the
live site the single source of truth — if it is lost, so is the history.

The output directory comes from STATS_PATH and is deliberately NOT committed:
the GitLab project is public, so a path in the repo would be a published path.
Set it as a masked CI variable.

    STATS_PATH=stats-<random>  python3 website/collect_stats.py
"""

import datetime
import html
import json
import os
import pathlib
import re
import sys
import urllib.error
import urllib.request

DOCKERHUB = "https://hub.docker.com/v2/repositories/hbbsoftware/deltasync-server/"
GITHUB_RELEASES = "https://api.github.com/repos/HBBSoftware/Keepass-DeltaSync/releases?per_page=100"
GHCR_PAGE = "https://github.com/orgs/HBBSoftware/packages/container/package/deltasync-server"

# The two numbers that count people rather than fetches. A registry pull is a
# machine asking for bytes; these are stores reporting an extension that is
# still installed. Added 3 Oct 2026, after three days of data showed ghcr
# climbing at a flat ~3.2/hour around the clock while Docker Hub — the same
# image, mirrored — moved by exactly zero. That is automation, not users.
AMO = "https://addons.mozilla.org/api/v5/addons/addon/deltasync-keepass-search-go/"
EDGE = ("https://microsoftedge.microsoft.com/addons/getproductdetailsbycrxid/"
        "dpmaneajjlanhipmbgdpdnfljiigdnjo")
# The Chrome Web Store has no public API for an item's numbers; the user count
# is only on the item page. hl=en pins the wording the parser looks for.
CHROME = "https://chromewebstore.google.com/detail/bilgianamdfdhkfhjhcmikpkpfcbilbe?hl=en"

SITE = os.environ.get("STATS_SITE", "https://deltasync.org")
STATS_PATH = os.environ.get("STATS_PATH", "")

WEBSITE_ROOT = pathlib.Path(__file__).resolve().parent
TIMEOUT = 30


def fetch(url, accept=None):
    # GitHub serves a stripped page to unknown agents, and Docker Hub rate-limits
    # them harder, so identify as a browser rather than as urllib.
    req = urllib.request.Request(url, headers={
        "User-Agent": "Mozilla/5.0 (compatible; deltasync-stats/1.0)",
        **({"Accept": accept} if accept else {}),
    })
    with urllib.request.urlopen(req, timeout=TIMEOUT) as r:
        return r.read().decode("utf-8", "replace")


def dockerhub_pulls():
    return json.loads(fetch(DOCKERHUB, "application/json")).get("pull_count")


def github_release_downloads():
    data = json.loads(fetch(GITHUB_RELEASES, "application/vnd.github+json"))
    if not isinstance(data, list):
        raise ValueError(f"unexpected releases payload: {str(data)[:120]}")
    return sum(a.get("download_count", 0) for r in data for a in r.get("assets", []))


def parse_count(s):
    """'1,234' -> 1234, '1.63K' -> 1630. GitHub abbreviates past 999."""
    s = s.replace(",", "")
    mult = {"k": 1_000, "m": 1_000_000}.get(s[-1:].lower(), 1)
    return round(float(s.rstrip("kKmM")) * mult)


def ghcr_downloads():
    """Scrape the package page. Returns {version: count}.

    The page's "Total downloads" is NOT used. Past 999 it reads like "1.63K",
    which the old pattern took as 1 — from 7 Oct 2026 every row said ghcr had
    one pull. Even parsed properly it has two significant digits, while the
    version counts are still exact, so the total is derived from those.
    """
    text = re.sub(r"\s+", " ", html.unescape(re.sub(r"<[^>]+>", " ", fetch(GHCR_PAGE))))

    # A version card reads, flattened:
    #   latest 0.5.0 Published 21 days ago · Digest … sha256:<hex> 420 Version downloads
    # so the tag list comes BEFORE its own count and immediately before the NEXT
    # card's. Reading forward from the number therefore labels every count with
    # the following version — which is why we walk backwards to the nearest
    # "Published" instead, and pick the version-looking token ("latest" is a
    # second tag on the same card, not a version).
    per = {}
    for m in re.finditer(r"([\d,.]+[KkMm]?) Version downloads", text):
        head = text[:m.start()]
        cut = head.rfind("Published")
        if cut < 0:
            continue
        tags = [t for t in head[max(0, cut - 60):cut].split() if re.fullmatch(r"\d[\w.+-]*", t)]
        if tags:
            per[tags[-1]] = parse_count(m.group(1))
    return per


def recompute_ghcr(samples):
    """Set every row's "ghcr" to the sum of all versions known by that date.

    Run over the whole series, so rows written by the old scraper are repaired
    too and the line is one definition throughout. A version that drops off the
    package page keeps its last count rather than vanishing from the sum —
    otherwise the total would fall whenever GitHub shows fewer cards. Older and
    untagged images never shown on the page are not in it, so this sits ~100
    below GitHub's own total; what matters is that it moves the same way.
    """
    known = {}
    for s in sorted(samples, key=lambda s: s["date"]):
        versions = s.get("ghcr_versions") or {}
        known.update(versions)
        s["ghcr"] = sum(known.values()) if versions else None


def amo_stats():
    """Firefox add-on: (average_daily_users, weekly_downloads).

    average_daily_users comes from telemetry and rounds down, so a handful of
    users can still read 0 — it is a floor, not a count.
    """
    d = json.loads(fetch(AMO, "application/json"))
    if "detail" in d:
        raise ValueError(d["detail"])
    return d.get("average_daily_users"), d.get("weekly_downloads")


def edge_installs():
    """Edge add-on: activeInstallCount — installs still present, not downloads."""
    return json.loads(fetch(EDGE, "application/json")).get("activeInstallCount")


def chrome_users():
    """Chrome Web Store: the "N users" on the item page — Google's count of
    browsers that have the extension installed and enabled, updated weekly.
    Past 1,000 the store rounds and adds a "+" ("1,000+ users"); then this is
    a floor, like AMO's figure."""
    page = fetch(CHROME)
    m = re.search(r">\s*([0-9][0-9,]*)\+?\s+users?\s*<", page)
    if not m:
        raise ValueError("no user count on the store page")
    return int(m.group(1).replace(",", ""))


def site_views():
    """Per-day page-view totals from px.php.

    Kept apart from the sampled counters rather than folded into a row: those
    are cumulative totals read at a moment, this is a count that belongs to a
    day. Plotting them on the same axis would invite reading one as the other.
    """
    data = json.loads(fetch(f"{SITE}/px.php?report={STATS_PATH}", "application/json"))
    return {day: sum(int(n) for n in pages.values()) for day, pages in data.items()}


def previous_history():
    """Read the series already published. A missing file is a fresh start."""
    url = f"{SITE}/{STATS_PATH}/stats.json"
    try:
        data = json.loads(fetch(url, "application/json"))
    except (urllib.error.HTTPError, urllib.error.URLError, ValueError) as e:
        print(f"  no previous history at {url} ({e}) — starting a new series")
        return []
    # A 404 is answered by the PHP app as a JSON error object, not as HTML, so a
    # successful parse does not yet mean we got our own file.
    if not isinstance(data, dict) or "samples" not in data:
        print("  previous file was not a stats document — starting a new series")
        return []
    return data["samples"]


def main() -> int:
    if not STATS_PATH:
        print("STATS_PATH is not set — refusing to write to a guessable path", file=sys.stderr)
        return 2

    today = datetime.datetime.now(datetime.timezone.utc).date().isoformat()
    row = {"date": today}

    # One dead source must not cost us the whole day's sample, so each is tried
    # on its own and a failure is recorded as null rather than raised.
    for name, fn in (("dockerhub", dockerhub_pulls),
                     ("github_releases", github_release_downloads),
                     ("edge_installs", edge_installs),
                     ("chrome_users", chrome_users)):
        try:
            row[name] = fn()
            print(f"  {name}: {row[name]}")
        except Exception as e:
            row[name] = None
            print(f"  {name}: FAILED ({e})")

    try:
        row["ghcr_versions"] = ghcr_downloads()
        print(f"  ghcr versions: {row['ghcr_versions']}")
    except Exception as e:
        row["ghcr_versions"] = {}
        print(f"  ghcr: FAILED ({e})")

    try:
        row["amo_users"], row["amo_weekly"] = amo_stats()
        print(f"  amo: {row['amo_users']} daily users, {row['amo_weekly']} weekly downloads")
    except Exception as e:
        row["amo_users"] = row["amo_weekly"] = None
        print(f"  amo: FAILED ({e})")

    try:
        views = site_views()
        print(f"  site views: {sum(views.values())} across {len(views)} days")
    except Exception as e:
        views = {}
        print(f"  site views: FAILED ({e})")

    samples = [s for s in previous_history() if s.get("date") != today]
    samples.append(row)
    samples.sort(key=lambda s: s["date"])
    recompute_ghcr(samples)

    out_dir = WEBSITE_ROOT / STATS_PATH
    out_dir.mkdir(parents=True, exist_ok=True)
    (out_dir / "stats.json").write_text(
        json.dumps({"generated": today, "samples": samples, "views": views},
                   indent=1, sort_keys=False) + "\n", encoding="utf-8")
    (out_dir / "index.html").write_text(PAGE, encoding="utf-8")
    # The counter lands in the webroot, not in the private directory: every page
    # references it, and only the report side is gated by the token.
    (WEBSITE_ROOT / "px.php").write_text(PX_PHP.replace("__TOKEN__", STATS_PATH), encoding="utf-8")
    print(f"wrote {len(samples)} samples to {out_dir}/stats.json")
    return 0


# Rewritten on every run so a change here ships with the next scheduled job.
# It links ../style.css so the page inherits the site's light/dark tokens, and
# carries noindex because the only thing keeping it private is that nobody links
# to it — robots.txt would have published the path instead of hiding it.
# The counter itself. Written out with the report token substituted in, for the
# same reason the dashboard is: this repo is public, so the secret lives in a CI
# variable and only the generator is committed.
#
# Counts page views and nothing else. No cookies, no JavaScript, no IP, no user
# agent, no referrer — a request adds one to one number for one page on one day,
# and nothing identifying is written down or held past the request. That is the
# most a privacy-first project should want, and it is why there are no "unique
# visitors" here: counting those means keeping something per person.
PX_PHP = """<?php
declare(strict_types=1);

// Generated by website/collect_stats.py — edit that, not this.
const REPORT_TOKEN = '__TOKEN__';
$store = __DIR__ . '/../stats-data/visits.json';

header('Cache-Control: no-store, max-age=0');

$report = (string)($_GET['report'] ?? '');
if ($report !== '') {
    // hash_equals so a wrong token cannot be found a character at a time.
    if (!hash_equals(REPORT_TOKEN, $report)) { http_response_code(404); exit; }
    header('Content-Type: application/json');
    echo is_file($store) ? (file_get_contents($store) ?: '{}') : '{}';
    exit;
}

// Answer with the pixel first; the page should never wait on our bookkeeping.
header('Content-Type: image/gif');
echo base64_decode('R0lGODlhAQABAIAAAAAAAP///yH5BAEAAAAALAAAAAABAAEAAAIBRAA7');
if (function_exists('fastcgi_finish_request')) { fastcgi_finish_request(); }

$page = (string)($_GET['p'] ?? '');
// Anything not of the shape "xx/name" is dropped rather than stored: the key
// ends up in a JSON file, so it must never be attacker-chosen.
if (!preg_match('~^[a-z]{2}/[a-z-]{1,40}$~', $page)) { exit; }

$dir = dirname($store);
if (!is_dir($dir) && !@mkdir($dir, 0700, true) && !is_dir($dir)) { exit; }

$fh = @fopen($store, 'c+');
if ($fh === false) { exit; }
if (flock($fh, LOCK_EX)) {
    $raw = stream_get_contents($fh);
    $data = $raw !== '' ? (json_decode($raw, true) ?: []) : [];
    $day = gmdate('Y-m-d');
    $data[$day][$page] = (int)($data[$day][$page] ?? 0) + 1;
    if (count($data) > 400) { ksort($data); $data = array_slice($data, -400, null, true); }
    ftruncate($fh, 0);
    rewind($fh);
    fwrite($fh, json_encode($data));
    fflush($fh);
    flock($fh, LOCK_UN);
}
fclose($fh);
"""


PAGE = """<!DOCTYPE html>
<html lang="da">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<meta name="robots" content="noindex, nofollow, noarchive">
<title>DeltaSync — udbredelse</title>
<link rel="stylesheet" href="../style.css">
<style>
  /* Kategoriske trin 1-5, i fast raekkefoelge. Lyse og moerke trin er valgt
     hver for sig og begge koert gennem validatoren: lysheds-baand, farvestyrke,
     farveblindheds-adskillelse og kontrast. Lys tema advarer om kontrast under
     3:1 for tre af dem — derfor baerer hver serie baade en farveprik OG sit navn
     i tekst, har sin vaerdi skrevet ved kurvens ende, og findes i tabellen.
     Identitet hviler aldrig paa farve alene. */
  :root { --s1:#2a78d6; --s2:#eb6834; --s3:#1baf7a; --s4:#eda100; --s5:#e87ba4; --s6:#008300; --s7:#7a5af0; }
  @media (prefers-color-scheme: dark) {
    :root { --s1:#3987e5; --s2:#d95926; --s3:#199e70; --s4:#c98500; --s5:#d55181; --s6:#008300; --s7:#9479f5; }
  }

  .wrap { max-width: 60rem; margin: 0 auto; padding: var(--space-8) var(--space-4); }
  .lede { color: var(--text-muted); max-width: 44rem; }

  h2.group { font-size: 1.1rem; margin: var(--space-12) 0 var(--space-2); }
  p.group-note { margin: 0 0 var(--space-6); color: var(--text-muted);
                 max-width: 44rem; font-size: 0.9rem; }

  .tiles { display: grid; gap: var(--space-4);
           grid-template-columns: repeat(auto-fit, minmax(12rem, 1fr));
           margin: 0 0 var(--space-8); }
  .tile { background: var(--bg-elev); border: 1px solid var(--border);
          border-radius: var(--radius-md); padding: var(--space-4); }
  .tile h3 { font-size: 0.8rem; font-weight: 600; margin: 0 0 var(--space-2);
             color: var(--text-muted); display: flex; align-items: center;
             gap: var(--space-2); line-height: 1.3; }
  .dot { width: 9px; height: 9px; border-radius: 50%; flex: none; }
  .big { font-size: 2rem; font-weight: 650; line-height: 1.1;
         font-variant-numeric: tabular-nums; }
  .delta { font-size: 0.8rem; color: var(--text-muted);
           font-variant-numeric: tabular-nums; }

  .panel { margin: 0 0 var(--space-8); }
  .panel h3 { font-size: 0.95rem; margin: 0 0 var(--space-1);
              display: flex; align-items: center; gap: var(--space-2); }
  .panel p { margin: 0 0 var(--space-3); font-size: 0.85rem; color: var(--text-muted); }
  .chart { position: relative; }
  svg { display: block; width: 100%; height: auto; overflow: visible; }
  .grid line { stroke: var(--border); stroke-width: 1; }
  .axis { fill: var(--text-muted); font-size: 11px; font-variant-numeric: tabular-nums; }
  .line { fill: none; stroke-width: 2; stroke-linecap: round; stroke-linejoin: round; }
  .end { stroke: var(--bg); stroke-width: 2; }
  .lbl { fill: var(--text); font-size: 11px; font-weight: 600;
         font-variant-numeric: tabular-nums; }
  .hair { stroke: var(--text-muted); stroke-width: 1; stroke-dasharray: 3 3; opacity: 0; }
  .hit { fill: transparent; }
  .tip { position: absolute; pointer-events: none; opacity: 0;
         transform: translate(-50%, -125%); background: var(--bg-elev);
         border: 1px solid var(--border); border-radius: var(--radius-sm);
         padding: var(--space-2) var(--space-3); font-size: 0.8rem;
         white-space: nowrap; box-shadow: var(--shadow-md);
         font-variant-numeric: tabular-nums; }
  .empty { color: var(--text-muted); font-style: italic; }

  table { border-collapse: collapse; width: 100%; font-size: 0.8rem;
          font-variant-numeric: tabular-nums; }
  th, td { text-align: right; padding: var(--space-2); border-bottom: 1px solid var(--border); }
  th:first-child, td:first-child { text-align: left; }
  details { margin: var(--space-8) 0; }
  summary { cursor: pointer; color: var(--link); font-size: 0.9rem; }
  .note { font-size: 0.85rem; color: var(--text-muted);
          border-left: 3px solid var(--border); padding-left: var(--space-4);
          margin: var(--space-8) 0 0; }
</style>
</head>
<body>
<div class="wrap">
  <h1>Udbredelse</h1>
  <p class="lede">Privat side — ikke linket fra deltasync.org og udelukket fra s&oslash;gemaskiner.
     Opdateres dagligt af et planlagt CI-job. <span id="gen"></span></p>

  <h2 class="group">Installationer</h2>
  <p class="group-note">De eneste tal der t&aelig;ller <em>mennesker</em>. En butik rapporterer
     en udvidelse der stadig er installeret; et registry rapporterer en maskine der bad om bytes.</p>
  <div class="tiles" id="tiles-people"></div>
  <div id="panels-people"></div>

  <h2 class="group">Sidevisninger på deltasync.org</h2>
  <p class="group-note">T\u00e6llet af en f\u00f8rsteparts 1&times;1-pixel, uden JavaScript og uden cookies.
     Der gemmes <em>ét tal pr. side pr. dag</em> og intet om hvem der åbnede den — ingen adresser,
     ingen browseroplysninger. Derfor st\u00e5r der visninger og ikke bes\u00f8gende: at t\u00e6lle
     personer kr\u00e6ver at man gemmer noget om hver enkelt.</p>
  <div class="tiles" id="tiles-views"></div>
  <div id="panels-views"></div>

  <h2 class="group">Hentninger fra registries</h2>
  <p class="group-note">Overvejende maskiner. M&aring;lt 30. sep &ndash; 2. okt 2026 voksede ghcr
     med 75 og 76 om dagen &mdash; og en m&aring;ling midt imellem viste <em>samme</em> takt om natten
     som midt p&aring; dagen. Mennesker har en d&oslash;gnrytme. Samtidig stod Docker Hub, som er
     n&oslash;jagtig samme image spejlet, helt stille. Forskellen er at TrueNAS-kataloget peger
     p&aring; ghcr, s&aring; alt der genneml&oslash;ber katalogets apps rammer kun den ene.</p>
  <div class="tiles" id="tiles-machines"></div>
  <div id="panels-machines"></div>

  <details>
    <summary>Vis alle tal som tabel</summary>
    <div id="table"></div>
  </details>

  <p class="note">GitLabs registry er ikke med: det offentligg&oslash;r ingen t&aelig;llere.
     F-Droid heller ikke &mdash; derfor er Android-brugere usynlige her, uanset hvor mange der er.
     AMO\u2019s brugertal kommer fra telemetri og runder ned, s&aring; en h&aring;ndfuld brugere
     kan stadig vise 0. L&aelig;s det som et gulv, ikke som en optælling.</p>
</div>

<script>
const PEOPLE = [
  { key: "amo_users", name: "Firefox \u2014 daglige brugere", color: "var(--s1)",
    note: "addons.mozilla.org. Gennemsnitligt antal installationer der sender telemetri." },
  { key: "edge_installs", name: "Edge \u2014 aktive installationer", color: "var(--s2)",
    note: "Microsofts butik. Installationer der stadig findes, ikke hentninger." },
  { key: "chrome_users", name: "Chrome \u2014 brugere", color: "var(--s7)",
    note: "Chrome Web Store. Browsere hvor udvidelsen er installeret og sl\u00e5et til; Google opdaterer tallet ugentligt." },
  { key: "github_releases", name: "GitHub \u2014 hentede filer", color: "var(--s3)",
    note: "Udgivelsesfiler, mest Android-APK\u2019er. En hentning er en handling, ikke et kald." },
];
const MACHINES = [
  { key: "ghcr", name: "ghcr.io \u2014 pulls", color: "var(--s4)",
    note: "Det registry TrueNAS-appen henter fra. Vokser j\u00e6vnt d\u00f8gnet rundt." },
  { key: "dockerhub", name: "Docker Hub \u2014 pulls", color: "var(--s5)",
    note: "Samme image, spejlet. Kontrolgruppen: intet automatisk peger herp\u00e5." },
];
const ALL = PEOPLE.concat(MACHINES);
const nf = new Intl.NumberFormat("da-DK");
const df = (s) => new Date(s + "T00:00:00Z").toLocaleDateString("da-DK", { day: "numeric", month: "short" });

fetch("stats.json", { cache: "no-cache" })
  .then((r) => r.json())
  .then(render)
  .catch((e) => {
    document.getElementById("panels-people").innerHTML =
      '<p class="empty">Kunne ikke l\u00e6se stats.json: ' + e + "</p>";
  });

function tile(rows, s) {
  const vals = rows.filter((r) => r[s.key] != null);
  const last = vals.length ? vals[vals.length - 1][s.key] : null;
  const prev = vals.length > 1 ? vals[vals.length - 2][s.key] : null;
  const d = last != null && prev != null ? last - prev : null;
  let sub = d == null ? "afventer n\u00e6ste m\u00e5ling"
                      : (d > 0 ? "+" : "") + nf.format(d) + " siden sidst";
  if (s.key === "amo_users") {
    const w = vals.length ? vals[vals.length - 1].amo_weekly : null;
    if (w != null) sub += " \u00b7 " + nf.format(w) + "/uge hentet";
  }
  return '<div class="tile"><h3><span class="dot" style="background:' + s.color + '"></span>' +
    s.name + '</h3><div class="big">' + (last == null ? "\u2014" : nf.format(last)) +
    '</div><div class="delta">' + sub + "</div></div>";
}

function render(doc) {
  const rows = doc.samples || [];
  document.getElementById("gen").textContent = rows.length
    ? "Senest opdateret " + df(doc.generated) : "";

  for (const [group, tid, pid] of [[PEOPLE, "tiles-people", "panels-people"],
                                   [MACHINES, "tiles-machines", "panels-machines"]]) {
    document.getElementById(tid).innerHTML = group.map((s) => tile(rows, s)).join("");
    document.getElementById(pid).innerHTML = group.map((s) =>
      '<section class="panel"><h3><span class="dot" style="background:' + s.color + '"></span>' +
      s.name + "</h3><p>" + s.note + '</p><div class="chart" id="c-' + s.key + '"></div></section>'
    ).join("");
    group.forEach((s) => drawChart(document.getElementById("c-" + s.key), rows, s));
  }

  // Sidevisninger holdes adskilt fra de kumulative taellere: de hoerer til en dag,
  // ikke til et maaletidspunkt, og samme akse ville invitere til at laese den ene
  // som den anden.
  const VIEWS = { key: "views", name: "Sidevisninger", color: "var(--s6)",
                  note: "Samlet antal sidevisninger pr. dag, alle sprog og sider." };
  const vrows = Object.keys(doc.views || {}).sort()
    .map((d) => ({ date: d, views: doc.views[d] }));
  document.getElementById("tiles-views").innerHTML = vrows.length
    ? tile(vrows, VIEWS) : '<div class="tile"><h3>Sidevisninger</h3><div class="big">\u2014</div>'
      + '<div class="delta">afventer f\u00f8rste m\u00e5ling</div></div>';
  document.getElementById("panels-views").innerHTML =
    '<section class="panel"><h3><span class="dot" style="background:' + VIEWS.color + '"></span>'
    + VIEWS.name + "</h3><p>" + VIEWS.note + '</p><div class="chart" id="c-views"></div></section>';
  drawChart(document.getElementById("c-views"), vrows, VIEWS);

  const cols = ["Dato"].concat(ALL.map((s) => s.name));
  document.getElementById("table").innerHTML = "<table><thead><tr>" +
    cols.map((c) => "<th>" + c + "</th>").join("") + "</tr></thead><tbody>" +
    rows.slice().reverse().map((r) => "<tr><td>" + r.date + "</td>" +
      ALL.map((s) => "<td>" + (r[s.key] == null ? "\u2014" : nf.format(r[s.key])) + "</td>").join("") +
      "</tr>").join("") + "</tbody></table>";
}

function drawChart(host, rows, s) {
  const pts = rows.filter((r) => r[s.key] != null).map((r) => ({ date: r.date, v: r[s.key] }));
  if (pts.length < 2) {
    host.innerHTML = '<p class="empty">' + (pts.length ? "\u00c9n m\u00e5ling indtil nu \u2014 " +
      nf.format(pts[0].v) + ". En kurve kr\u00e6ver mindst to." : "Ingen m\u00e5linger endnu.") + "</p>";
    return;
  }
  const lo = Math.min.apply(null, pts.map((p) => p.v));
  const hi = Math.max.apply(null, pts.map((p) => p.v));
  // En serie der ikke har rykket sig baerer én oplysning, og en graf er den
  // forkerte form til én oplysning: den ville vise en vandret streg midt i et
  // tomt felt. Sig det i stedet. Flytter serien sig senere, kommer grafen af
  // sig selv.
  if (hi === lo) {
    host.innerHTML = '<p class="empty">U\u00e6ndret p\u00e5 ' + nf.format(hi) +
      " gennem " + pts.length + " m\u00e5linger (" + df(pts[0].date) + " \u2013 " +
      df(pts[pts.length - 1].date) + ").</p>";
    return;
  }
  const W = 720, H = 170, L = 52, R = 46, T = 14, B = 28;
  const iw = W - L - R, ih = H - T - B;
  // En helt flad serie ville give nul spaendvidde og dividere med nul. Den er
  // ogsaa et resultat i sig selv — Docker Hub staar stille — saa den skal tegnes
  // som en vandret streg midt i feltet, ikke skjules.
  const pad = (hi - lo) * 0.12;
  const y0 = lo - pad, y1 = hi + pad;
  const X = (i) => L + (pts.length === 1 ? iw / 2 : (i / (pts.length - 1)) * iw);
  const Y = (v) => T + ih - ((v - y0) / (y1 - y0)) * ih;

  const ticks = [lo, (lo + hi) / 2, hi];
  let svg = '<svg viewBox="0 0 ' + W + " " + H + '" role="img" aria-label="' +
    s.name + ', udvikling over tid">';
  svg += '<g class="grid">' + ticks.map((t) =>
    '<line x1="' + L + '" y1="' + Y(t).toFixed(1) + '" x2="' + (W - R) + '" y2="' + Y(t).toFixed(1) + '"/>'
  ).join("") + "</g>";
  svg += '<g class="axis" text-anchor="end">' + ticks.map((t) =>
    '<text x="' + (L - 8) + '" y="' + (Y(t) + 4).toFixed(1) + '">' + nf.format(Math.round(t)) + "</text>"
  ).join("") + "</g>";
  svg += '<g class="axis"><text x="' + L + '" y="' + (H - 8) + '">' + df(pts[0].date) +
    '</text><text x="' + (W - R) + '" y="' + (H - 8) + '" text-anchor="end">' +
    df(pts[pts.length - 1].date) + "</text></g>";
  svg += '<path class="line" stroke="' + s.color + '" d="' +
    pts.map((p, i) => (i ? "L" : "M") + X(i).toFixed(1) + " " + Y(p.v).toFixed(1)).join(" ") + '"/>';
  const lastI = pts.length - 1;
  svg += '<circle class="end" cx="' + X(lastI).toFixed(1) + '" cy="' + Y(pts[lastI].v).toFixed(1) +
    '" r="5" fill="' + s.color + '"/>';
  svg += '<text class="lbl" x="' + (W - R + 8) + '" y="' + (Y(pts[lastI].v) + 4).toFixed(1) + '">' +
    nf.format(pts[lastI].v) + "</text>";
  svg += '<line class="hair" y1="' + T + '" y2="' + (T + ih) + '"/>';
  svg += '<rect class="hit" x="' + L + '" y="' + T + '" width="' + iw + '" height="' + ih + '"/>';
  svg += "</svg>";
  host.innerHTML = svg + '<div class="tip"></div>';

  const el = host.querySelector("svg"), hair = host.querySelector(".hair"),
        tip = host.querySelector(".tip"), hit = host.querySelector(".hit");
  hit.addEventListener("pointermove", (ev) => {
    const box = el.getBoundingClientRect();
    const sx = (ev.clientX - box.left) / box.width * W;
    let i = Math.round(((sx - L) / iw) * (pts.length - 1));
    i = Math.max(0, Math.min(pts.length - 1, i));
    hair.setAttribute("x1", X(i).toFixed(1));
    hair.setAttribute("x2", X(i).toFixed(1));
    hair.style.opacity = 1;
    tip.style.opacity = 1;
    tip.style.left = (X(i) / W * box.width) + "px";
    tip.style.top = (Y(pts[i].v) / H * box.height) + "px";
    tip.innerHTML = "<strong>" + nf.format(pts[i].v) + "</strong> \u00b7 " + df(pts[i].date);
  });
  hit.addEventListener("pointerleave", () => { hair.style.opacity = 0; tip.style.opacity = 0; });
}
</script>
</body>
</html>
"""


if __name__ == "__main__":
    raise SystemExit(main())
