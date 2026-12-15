#!/usr/bin/env python3
# Copyright 2026 The osvbng Authors
# Licensed under the GNU Affero General Public License v3.0 or later.
# SPDX-License-Identifier: AGPL-3.0-or-later

"""A load run's report, from its result file and nothing else (LOAD-19).

    report.py result.json report.html

The result file is what the suite wrote: the generator's trials
(loadrig.py), the box's own counters sampled through the run
(vpp_sampler.py) and the two nodes' facts (node.sh context). The page
is one self-contained HTML file: the figures are drawn in the browser
from the same JSON, embedded, so every number on it can be read back
out of it.
"""

import html
import json
import sys


def rate_series(samples, key, scale=1.0):
    """Per-interval rates from cumulative counters."""
    out = []
    prev = None
    for s in samples:
        if key not in s:
            continue
        if prev is not None and s['t'] > prev['t']:
            out.append([s['t'], max(0.0, (s[key] - prev[key]) / (s['t'] - prev['t'])) * scale])
        prev = s
    return out


def summarise(result):
    """Everything the page shows, computed once here so the page's
    script only draws."""
    phases = result.get('phases', [])
    box = result.get('box', {})
    bs = box.get('samples', [])
    view = {'name': result.get('spec', {}).get('name', 'load run'), 'spec': result.get('spec', {}),
            'commit': result.get('commit'), 'started': result.get('started'), 'phases': [], 'charts': {}}
    t0 = phases[0]['t_start'] if phases else result.get('started', 0)
    view['t0'] = t0

    up_tx, up_rx, down_tx, down_rx, loss_up, loss_down = [], [], [], [], [], []
    for p in phases:
        s = p.get('samples', [])
        # Layer 1 gigabits: the generator's octets, which include the
        # FCS, and the 20 of preamble and gap the wire adds a frame.
        for key, bkey, dst in (('up_tx', 'up_tx_bytes', up_tx), ('up_rx', 'up_rx_bytes', up_rx),
                               ('down_tx', 'down_tx_bytes', down_tx), ('down_rx', 'down_rx_bytes', down_rx)):
            prev = None
            for x in s:
                if key not in x:
                    continue
                if prev is not None and x['t'] > prev['t']:
                    dt = x['t'] - prev['t']
                    frames = x[key] - prev[key]
                    octets = x[bkey] - prev[bkey]
                    dst.append([x['t'] - t0, (octets + 20.0 * frames) * 8 / 1e9 / dt, frames / 1e6 / dt])
                prev = x
        for d, tx, rx, dst in (('upstream', 'up_tx', 'up_rx', loss_up), ('downstream', 'down_tx', 'down_rx', loss_down)):
            prev = None
            for x in s:
                if tx not in x:
                    continue
                if prev is not None:
                    sent = x[tx] - prev[tx]
                    got = x[rx] - prev[rx]
                    # A sample reads the two ports a moment apart, so
                    # one interval can show a few frames more received
                    # than sent; the trial's own totals are exact.
                    dst.append([x['t'] - t0, max(0.0, (sent - got) / float(sent) * 1e6) if sent > 0 else 0.0])
                prev = x
        row = {'name': p['name'], 'offered_gbps': p['offered_gbps'], 'seconds': p['seconds'],
               't_start': p['t_start'] - t0, 't_end': p['t_end'] - t0,
               'short': p['generator'].get('short', False), 'generator_cpu': p['generator']['cpu_util'],
               'churn': p.get('churn')}
        for d in ('upstream', 'downstream'):
            e = p[d]
            row[d] = {k: e.get(k) for k in ('tx', 'rx', 'lost', 'loss_ratio', 'mpps', 'gbps_l1', 'probe',
                                              'latency_usec', 'probe_errors', 'box_missed')}
            # A port also counts the neighbours' own frames (ARP, LLDP),
            # so a trial that lost nothing can read a few frames more
            # received than sent: that is no loss.
            if row[d]['lost'] is not None and row[d]['lost'] < 0:
                row[d]['lost'], row[d]['loss_ratio'] = 0, 0.0
            if p.get('churn') and e.get('box_missed') is not None:
                # The ports of a churn trial also count the frames of
                # the subscribers being set up; the loss shown is what
                # the box's own ports missed.
                row[d]['lost'] = e['box_missed']
                row[d]['loss_ratio'] = e['box_missed'] / float(e['tx']) if e['tx'] else None
        row['box'] = p.get('box')
        view['phases'].append(row)
    view['charts']['throughput'] = {'up_tx': up_tx, 'up_rx': up_rx, 'down_tx': down_tx, 'down_rx': down_rx}
    view['charts']['loss'] = {'upstream': loss_up, 'downstream': loss_down}

    # The box's own view, from VPP's statistics segment.
    workers = {}
    vectors = {}
    ifaces = {}
    for i in range(1, len(bs)):
        a, b = bs[i - 1], bs[i]
        dt = b['t'] - a['t']
        if dt <= 0:
            continue
        for th, w in b.get('threads', {}).items():
            pa = a.get('threads', {}).get(th)
            if not pa or th == '0':
                continue
            workers.setdefault(th, []).append([b['t'] - t0, (w.get('rx_packets', 0) - pa.get('rx_packets', 0)) / dt / 1e6])
            vectors.setdefault(th, []).append([b['t'] - t0, w.get('vector_rate', 0.0)])
        for name, c in b.get('interfaces', {}).items():
            pa = a.get('interfaces', {}).get(name)
            if not pa:
                continue
            for k in ('rx_packets', 'tx_packets', 'drops', 'rx_miss', 'rx_no_buf', 'tx_error', 'rx_error'):
                if k in c and k in pa:
                    ifaces.setdefault(name, {}).setdefault(k, []).append([b['t'] - t0, (c[k] - pa[k]) / dt])
    view['charts']['workers'] = workers
    view['charts']['vectors'] = vectors
    view['charts']['interfaces'] = ifaces
    if bs:
        view['workers'] = len([t for t in bs[-1].get('threads', {}) if t != '0'])

    # Clocks a packet by graph node, from the per-node counters read
    # after each trial (vpp_sampler.py): summed over the workers and
    # over the trials on this page, then set against the packets that
    # came in, so the bars add up to what one forwarded packet cost.
    nodes, total_in, seconds = {}, 0.0, 0.0
    spans = [(p['t_start'], p['t_end']) for p in phases]
    for rt in box.get('runtime', []):
        if not any(rt['t_start'] < e and rt['t_end'] > b for b, e in spans):
            continue
        seconds += rt['t_end'] - rt['t_start']
        for th, per in rt.get('threads', {}).items():
            if th == '0':
                continue
            for name, n in per.items():
                e = nodes.setdefault(name, {'clocks': 0.0, 'vectors': 0.0, 'calls': 0.0})
                e['clocks'] += n['clocks']
                e['vectors'] += n['vectors']
                e['calls'] += n['calls']
                if name == 'dpdk-input':
                    total_in += n['vectors']
    if nodes and total_in:
        rows = []
        for name, e in nodes.items():
            rows.append({'node': name, 'clocks_per_packet': e['clocks'] / e['vectors'],
                         'vectors_per_call': e['vectors'] / e['calls'] if e['calls'] else 0.0,
                         'share': e['vectors'] / total_in,
                         'clocks_per_forwarded': e['clocks'] / total_in})
        rows.sort(key=lambda r: -r['clocks_per_forwarded'])
        view['nodes'] = rows
        view['clocks_per_packet'] = sum(r['clocks_per_forwarded'] for r in rows)
        din = nodes.get('dpdk-input')
        view['graph_clocks'] = sum(r['clocks_per_forwarded'] for r in rows if r['node'] != 'dpdk-input' and r['share'] > 0.01)
        view['input_vector'] = din['vectors'] / din['calls'] if din and din['calls'] else None
        view['nodes'] = [r for r in rows if r['share'] > 0.01]
        offered = sum((p['upstream']['tx'] + p['downstream']['tx']) for p in phases)
        dur = sum(p['seconds'] for p in phases)
        view['box_mpps'] = offered / dur / 1e6 if dur else None
    view['box_context'] = box.get('context', {})
    view['node'] = result.get('node', {})
    view['generator_node'] = result.get('generator_node', {})
    view['generator'] = result.get('generator', {})
    view['subscribers'] = result.get('subscribers', {})
    view['streams'] = result.get('streams', {})
    view['search'] = result.get('search')
    view['events'] = result.get('events', [])
    view['valid'] = result.get('valid')
    return view


PAGE = r'''<!DOCTYPE html>
<html lang="en">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<title>__TITLE__</title>
<style>
.viz-root {
  color-scheme: light;
  --page: #f9f9f9; --surface-1: #ffffff; --text-primary: #191919; --text-secondary: #666666;
  --grid: #e7e7e7; --axis: #c2c2c2; --border: rgba(11,11,11,0.10);
  --series-1: #257de0; --series-2: #f47230; --series-3: #00b894; --series-4: #f2a600;
  --series-5: #ee7fac; --series-6: #008a17; --series-7: #6a4ce2; --series-8: #ec4647;
  --good: #0aac23; --warning: #fbb315; --critical: #dc3c3d; --good-text: #006c10;
}
@media (prefers-color-scheme: dark) {
  :root:where(:not([data-theme="light"])) .viz-root {
    color-scheme: dark;
    --page: #0b0b0b; --surface-1: #191919; --text-primary: #efefef; --text-secondary: #9c9c9c;
    --grid: #303030; --axis: #474747; --border: rgba(255,255,255,0.10);
    --series-1: #338ced; --series-2: #e76624; --series-3: #00a888; --series-4: #d28e05;
    --series-5: #e24d8b; --series-6: #0aac23; --series-7: #9887ef; --series-8: #eb6263;
    --good-text: #53c556;
  }
}
:root[data-theme="dark"] .viz-root {
  color-scheme: dark;
  --page: #0b0b0b; --surface-1: #191919; --text-primary: #efefef; --text-secondary: #9c9c9c;
  --grid: #303030; --axis: #474747; --border: rgba(255,255,255,0.10);
  --series-1: #338ced; --series-2: #e76624; --series-3: #00a888; --series-4: #d28e05;
  --series-5: #e24d8b; --series-6: #0aac23; --series-7: #9887ef; --series-8: #eb6263;
  --good-text: #53c556;
}
html, body { margin: 0; }
.viz-root { background: var(--page); color: var(--text-primary); min-height: 100vh;
  font: 14px/1.45 system-ui, -apple-system, "Segoe UI", Roboto, sans-serif; }
main { max-width: 1120px; margin: 0 auto; padding: 32px 20px 64px; }
h1 { font-size: 24px; margin: 0 0 4px; font-weight: 650; }
h2 { font-size: 16px; margin: 36px 0 4px; font-weight: 650; }
p.sub { color: var(--text-secondary); margin: 0 0 14px; max-width: 78ch; }
.meta { color: var(--text-secondary); margin: 0 0 20px; }
.verdict { display: inline-flex; align-items: center; gap: 8px; padding: 6px 12px; border-radius: 6px;
  border: 1px solid var(--border); background: var(--surface-1); font-weight: 600; margin: 0 0 20px; }
.verdict .dot { width: 10px; height: 10px; border-radius: 50%; }
.tiles { display: grid; grid-template-columns: repeat(auto-fit, minmax(170px, 1fr)); gap: 12px; }
.tile { background: var(--surface-1); border: 1px solid var(--border); border-radius: 8px; padding: 14px 16px; }
.tile .k { color: var(--text-secondary); font-size: 12px; }
.tile .v { font-size: 24px; font-weight: 650; margin-top: 2px; font-variant-numeric: tabular-nums; }
.tile .n { color: var(--text-secondary); font-size: 12px; margin-top: 2px; }
.card { background: var(--surface-1); border: 1px solid var(--border); border-radius: 8px; padding: 16px 16px 10px; margin-top: 12px; }
.card h3 { font-size: 13px; margin: 0; font-weight: 600; }
.card .cap { color: var(--text-secondary); font-size: 12px; margin: 2px 0 8px; }
.grid2 { display: grid; grid-template-columns: repeat(auto-fit, minmax(420px, 1fr)); gap: 12px; }
.legend { display: flex; flex-wrap: wrap; gap: 4px 16px; font-size: 12px; color: var(--text-secondary); margin: 0 0 6px; }
.legend span { display: inline-flex; align-items: center; gap: 6px; }
.legend i { display: inline-block; width: 14px; height: 2px; border-radius: 1px; }
.legend i.box { height: 10px; width: 10px; border-radius: 2px; }
svg { display: block; width: 100%; height: auto; overflow: visible; }
svg text { fill: var(--text-secondary); font-size: 11px; font-variant-numeric: tabular-nums; }
.tip { position: fixed; pointer-events: none; background: var(--surface-1); border: 1px solid var(--border);
  border-radius: 6px; padding: 8px 10px; font-size: 12px; box-shadow: 0 4px 14px rgba(0,0,0,0.12); display: none; z-index: 10; min-width: 150px; }
.tip .h { color: var(--text-secondary); margin-bottom: 4px; }
.tip .r { display: flex; justify-content: space-between; gap: 14px; align-items: center; }
.tip .r b { font-variant-numeric: tabular-nums; }
.tip .r span { display: inline-flex; align-items: center; gap: 6px; color: var(--text-secondary); }
.tip .r i { display: inline-block; width: 12px; height: 2px; }
table { border-collapse: collapse; width: 100%; font-size: 13px; }
th, td { text-align: left; padding: 6px 10px; border-bottom: 1px solid var(--grid); vertical-align: top; }
th { color: var(--text-secondary); font-weight: 600; font-size: 12px; }
td.num, th.num { text-align: right; font-variant-numeric: tabular-nums; }
.scroll { overflow-x: auto; }
.flag { display: inline-flex; align-items: center; gap: 6px; }
.flag .dot { width: 8px; height: 8px; border-radius: 50%; }
details { margin-top: 10px; } summary { cursor: pointer; color: var(--text-secondary); font-size: 12px; }
footer { color: var(--text-secondary); font-size: 12px; margin-top: 40px; }
</style>
</head>
<body>
<div class="viz-root"><main id="main"></main><div class="tip" id="tip"></div></div>
<script id="data" type="application/json">__DATA__</script>
<script>
(function () {
'use strict';
var V = JSON.parse(document.getElementById('data').textContent);
var main = document.getElementById('main');
var tip = document.getElementById('tip');
var NS = 'http://www.w3.org/2000/svg';
var SERIES = ['--series-1', '--series-2', '--series-3', '--series-4', '--series-5', '--series-6', '--series-7', '--series-8'];

function el(tag, attrs, text) {
  var e = document.createElement(tag);
  for (var k in (attrs || {})) e.setAttribute(k, attrs[k]);
  if (text !== undefined && text !== null) e.textContent = text;
  return e;
}
function sv(tag, attrs) {
  var e = document.createElementNS(NS, tag);
  for (var k in (attrs || {})) e.setAttribute(k, attrs[k]);
  return e;
}
function fmt(x, d) {
  if (x === null || x === undefined || isNaN(x)) return '-';
  return Number(x).toLocaleString('en-GB', {minimumFractionDigits: d, maximumFractionDigits: d});
}
function pct(r) {
  if (r === null || r === undefined) return '-';
  if (r === 0) return '0';
  var p = r * 100;
  return (Math.abs(p) < 0.001 ? p.toExponential(1) : fmt(p, 4)) + '%';
}
function clock(s) {
  var m = Math.floor(s / 60), r = Math.round(s - m * 60);
  return m + ':' + (r < 10 ? '0' : '') + r;
}
function niceMax(v) {
  if (!(v > 0)) return 1;
  var p = Math.pow(10, Math.floor(Math.log10(v))), n = v / p;
  var step = n <= 1 ? 1 : n <= 2 ? 2 : n <= 2.5 ? 2.5 : n <= 5 ? 5 : 10;
  return step * p;
}
function section(title, sub) {
  main.appendChild(el('h2', {}, title));
  if (sub) main.appendChild(el('p', {'class': 'sub'}, sub));
}
function card(parent, title, cap) {
  var c = el('div', {'class': 'card'});
  c.appendChild(el('h3', {}, title));
  if (cap) c.appendChild(el('div', {'class': 'cap'}, cap));
  parent.appendChild(c);
  return c;
}
function legend(parent, items, boxes) {
  var l = el('div', {'class': 'legend'});
  items.forEach(function (it) {
    var s = el('span');
    var i = el('i', boxes ? {'class': 'box'} : {});
    i.style.background = 'var(' + it.color + ')';
    s.appendChild(i);
    s.appendChild(document.createTextNode(it.name));
    l.appendChild(s);
  });
  parent.appendChild(l);
}
function showTip(evt, head, rows) {
  tip.textContent = '';
  tip.appendChild(el('div', {'class': 'h'}, head));
  rows.forEach(function (r) {
    var row = el('div', {'class': 'r'});
    var name = el('span');
    if (r.color) { var i = el('i'); i.style.background = 'var(' + r.color + ')'; name.appendChild(i); }
    name.appendChild(document.createTextNode(r.name));
    row.appendChild(name);
    row.appendChild(el('b', {}, r.value));
    tip.appendChild(row);
  });
  tip.style.display = 'block';
  var w = tip.offsetWidth, x = evt.clientX + 14;
  if (x + w > window.innerWidth - 8) x = evt.clientX - w - 14;
  tip.style.left = x + 'px';
  tip.style.top = (evt.clientY + 14) + 'px';
}
function hideTip() { tip.style.display = 'none'; }

// A line chart over the run's time, every series on one axis, with a
// crosshair that reads every series at the nearest sample.
function lineChart(parent, series, opt) {
  series = series.filter(function (s) { return s.points && s.points.length; });
  if (!series.length) { parent.appendChild(el('div', {'class': 'cap'}, 'No samples.')); return; }
  if (series.length > 1) legend(parent, series);
  var W = 720, H = opt.height || 220, L = 52, R = 14, T = 10, B = 26;
  var xmin = Infinity, xmax = -Infinity, ymax = 0;
  series.forEach(function (s) { s.points.forEach(function (p) {
    if (p[0] < xmin) xmin = p[0]; if (p[0] > xmax) xmax = p[0]; if (p[1] > ymax) ymax = p[1]; }); });
  if (opt.ymin_top && ymax < opt.ymin_top) ymax = opt.ymin_top;
  ymax = niceMax(ymax * 1.05);
  if (xmax <= xmin) xmax = xmin + 1;
  var X = function (t) { return L + (t - xmin) / (xmax - xmin) * (W - L - R); };
  var Y = function (v) { return H - B - v / ymax * (H - T - B); };
  var svg = sv('svg', {viewBox: '0 0 ' + W + ' ' + H, role: 'img', 'aria-label': opt.label || ''});
  for (var i = 0; i <= 4; i++) {
    var v = ymax * i / 4, y = Y(v);
    svg.appendChild(sv('line', {x1: L, x2: W - R, y1: y, y2: y, stroke: i ? 'var(--grid)' : 'var(--axis)', 'stroke-width': 1}));
    var t = sv('text', {x: L - 8, y: y + 4, 'text-anchor': 'end'});
    t.textContent = fmt(v, ymax >= 100 ? 0 : ymax >= 10 ? 1 : 2);
    svg.appendChild(t);
  }
  var span = xmax - xmin, step = span <= 90 ? 15 : span <= 300 ? 60 : span <= 900 ? 120 : span <= 3600 ? 600 : 1800;
  for (var x = Math.ceil(xmin / step) * step; x <= xmax; x += step) {
    var tx = sv('text', {x: X(x), y: H - 8, 'text-anchor': 'middle'});
    tx.textContent = clock(x);
    svg.appendChild(tx);
  }
  (opt.bands || []).forEach(function (b) {
    if (b.t_start <= xmin) return;
    svg.appendChild(sv('line', {x1: X(b.t_start), x2: X(b.t_start), y1: T, y2: H - B, stroke: 'var(--grid)', 'stroke-width': 1}));
  });
  var unit = sv('text', {x: L, y: T - 1, 'text-anchor': 'start'});
  unit.textContent = opt.unit || '';
  svg.appendChild(unit);
  series.forEach(function (s) {
    // A gap in the samples (the trials of a search that are not
    // sampled, the pause between steps) is a gap in the line, not a
    // slope across it.
    var d = s.points.map(function (p, i) {
      var brk = !i || p[0] - s.points[i - 1][0] > 5;
      return (brk ? 'M' : 'L') + X(p[0]).toFixed(1) + ' ' + Y(p[1]).toFixed(1);
    }).join(' ');
    svg.appendChild(sv('path', {d: d, fill: 'none', stroke: 'var(' + s.color + ')', 'stroke-width': 2,
      'stroke-linejoin': 'round', 'stroke-linecap': 'round', 'stroke-dasharray': s.dash || ''}));
  });
  var hair = sv('line', {y1: T, y2: H - B, stroke: 'var(--axis)', 'stroke-width': 1, visibility: 'hidden'});
  svg.appendChild(hair);
  var dots = series.map(function (s) {
    var c = sv('circle', {r: 4, fill: 'var(' + s.color + ')', stroke: 'var(--surface-1)', 'stroke-width': 2, visibility: 'hidden'});
    svg.appendChild(c);
    return c;
  });
  var hit = sv('rect', {x: L, y: T, width: W - L - R, height: H - T - B, fill: 'transparent'});
  svg.appendChild(hit);
  function nearest(points, t) {
    var lo = 0, hi = points.length - 1;
    while (hi - lo > 1) { var m = (lo + hi) >> 1; if (points[m][0] < t) lo = m; else hi = m; }
    return Math.abs(points[lo][0] - t) <= Math.abs(points[hi][0] - t) ? points[lo] : points[hi];
  }
  hit.addEventListener('pointermove', function (evt) {
    var box = svg.getBoundingClientRect();
    var t = xmin + ((evt.clientX - box.left) / box.width * W - L) / (W - L - R) * (xmax - xmin);
    var first = nearest(series[0].points, t);
    hair.setAttribute('x1', X(first[0])); hair.setAttribute('x2', X(first[0])); hair.setAttribute('visibility', 'visible');
    var rows = series.map(function (s, i) {
      var p = nearest(s.points, first[0]);
      dots[i].setAttribute('cx', X(p[0])); dots[i].setAttribute('cy', Y(p[1])); dots[i].setAttribute('visibility', 'visible');
      return {name: s.name, color: s.color, value: fmt(p[1], opt.digits === undefined ? 2 : opt.digits) + (opt.suffix || '')};
    });
    showTip(evt, clock(first[0]) + ' into the run', rows);
  });
  hit.addEventListener('pointerleave', function () {
    hair.setAttribute('visibility', 'hidden');
    dots.forEach(function (d) { d.setAttribute('visibility', 'hidden'); });
    hideTip();
  });
  parent.appendChild(svg);
}

// Horizontal bars from one baseline, a value at each tip.
function barChart(parent, rows, opt) {
  if (!rows.length) { parent.appendChild(el('div', {'class': 'cap'}, 'No data.')); return; }
  var W = 720, rowH = 24, L = opt.left || 190, R = 70, T = 6;
  var H = T + rows.length * rowH + 6;
  var max = niceMax(Math.max.apply(null, rows.map(function (r) { return r.value; })));
  var svg = sv('svg', {viewBox: '0 0 ' + W + ' ' + H, role: 'img', 'aria-label': opt.label || ''});
  svg.appendChild(sv('line', {x1: L, x2: L, y1: T, y2: H - 6, stroke: 'var(--axis)', 'stroke-width': 1}));
  rows.forEach(function (r, i) {
    var y = T + i * rowH + 4, w = Math.max(1, r.value / max * (W - L - R)), h = rowH - 8, rad = Math.min(4, w);
    var name = sv('text', {x: L - 8, y: y + h / 2 + 4, 'text-anchor': 'end'});
    name.textContent = r.name;
    svg.appendChild(name);
    var d = 'M' + L + ' ' + y + ' h' + (w - rad) + ' a' + rad + ' ' + rad + ' 0 0 1 ' + rad + ' ' + rad +
            ' v' + (h - 2 * rad) + ' a' + rad + ' ' + rad + ' 0 0 1 ' + (-rad) + ' ' + rad + ' h' + (-(w - rad)) + ' z';
    var bar = sv('path', {d: d, fill: 'var(' + (r.color || '--series-1') + ')'});
    svg.appendChild(bar);
    var val = sv('text', {x: L + w + 6, y: y + h / 2 + 4});
    val.textContent = fmt(r.value, opt.digits === undefined ? 1 : opt.digits);
    svg.appendChild(val);
    var hit = sv('rect', {x: 0, y: T + i * rowH, width: W, height: rowH, fill: 'transparent'});
    hit.addEventListener('pointermove', function (evt) { bar.setAttribute('opacity', 0.8); showTip(evt, r.name, r.tip || []); });
    hit.addEventListener('pointerleave', function () { bar.setAttribute('opacity', 1); hideTip(); });
    svg.appendChild(hit);
  });
  parent.appendChild(svg);
}

function tile(parent, k, v, n) {
  var t = el('div', {'class': 'tile'});
  t.appendChild(el('div', {'class': 'k'}, k));
  t.appendChild(el('div', {'class': 'v'}, v));
  if (n) t.appendChild(el('div', {'class': 'n'}, n));
  parent.appendChild(t);
}
function table(parent, heads, rows) {
  var wrap = el('div', {'class': 'scroll'}), t = el('table'), tr = el('tr');
  heads.forEach(function (h) { tr.appendChild(el('th', h.num ? {'class': 'num'} : {}, h.name)); });
  t.appendChild(tr);
  rows.forEach(function (r) {
    var row = el('tr');
    r.forEach(function (c, i) {
      var td = el('td', heads[i].num ? {'class': 'num'} : {});
      if (c && c.flag) {
        var f = el('span', {'class': 'flag'}), d = el('span', {'class': 'dot'});
        d.style.background = 'var(--' + c.flag + ')';
        f.appendChild(d); f.appendChild(document.createTextNode(c.text));
        td.appendChild(f);
      } else td.textContent = c;
      row.appendChild(td);
    });
    t.appendChild(row);
  });
  wrap.appendChild(t);
  parent.appendChild(wrap);
}

// ---- the page ----
var P = V.phases, last = P[P.length - 1] || null;
main.appendChild(el('h1', {}, V.name));
var when = V.started ? new Date(V.started * 1000).toISOString().replace('T', ' ').slice(0, 16) + ' UTC' : '';
main.appendChild(el('div', {'class': 'meta'}, [when, V.commit ? 'osvbng ' + V.commit : '', (V.node.cpu_model || '')].filter(Boolean).join('  |  ')));

var worst = 0, lostAny = false, generatorShort = false;
P.forEach(function (p) {
  ['upstream', 'downstream'].forEach(function (d) {
    if (p[d].loss_ratio > worst) worst = p[d].loss_ratio;
    if (p[d].lost > 0) lostAny = true;
  });
  if (p.short) generatorShort = true;
});
var verdict = el('div', {'class': 'verdict'}), dot = el('span', {'class': 'dot'});
var state = (V.valid && V.valid.ok === false) ? ['critical', 'Not valid: ' + V.valid.reason] :
            generatorShort ? ['warning', 'The generator could not offer every rate asked: figures at those rates are not the box\'s'] :
            !lostAny ? ['good', 'Stable: no frame lost in any trial'] :
            worst <= 0.005 ? ['warning', 'Loss within 0.5 percent: worst trial ' + pct(worst)] :
            ['critical', 'Loss beyond 0.5 percent: worst trial ' + pct(worst)];
dot.style.background = 'var(--' + state[0] + ')';
verdict.appendChild(dot); verdict.appendChild(document.createTextNode(state[1]));
main.appendChild(verdict);

var tiles = el('div', {'class': 'tiles'});
main.appendChild(tiles);
if (V.search) {
  V.search.forEach(function (s) {
    tile(tiles, s.loss_goal === 0 ? 'Throughput, zero loss' : 'Throughput, within ' + fmt(s.loss_goal * 100, 1) + '% loss',
         fmt(s.throughput_gbps, 1) + ' Gb/s',
         (s.bounded_by_generator ? 'at least: all the generator could offer. ' : s.reached_max ? 'at least: the most asked for. ' : '') + fmt(s.throughput_pps / 1e6, 2) + ' Mpps each way');
  });
} else if (last) {
  tile(tiles, 'Offered each way', fmt(last.offered_gbps, 1) + ' Gb/s', fmt(last.upstream.mpps, 2) + ' Mpps, layer 1 rate');
}
if (last) {
  tile(tiles, 'Loss upstream', pct(last.upstream.loss_ratio), fmt(last.upstream.lost, 0) + ' of ' + fmt(last.upstream.tx, 0) + ' frames');
  tile(tiles, 'Loss downstream', pct(last.downstream.loss_ratio), fmt(last.downstream.lost, 0) + ' of ' + fmt(last.downstream.tx, 0) + ' frames');
  var lu = last.upstream.latency_usec, ld = last.downstream.latency_usec || last.upstream.latency_usec;
  if (lu && ld) tile(tiles, 'Latency, average', fmt(Math.max(lu.average, ld.average), 0) + ' us', 'max ' + fmt(Math.max(lu.max, ld.max), 0) + ' us, through the box and back');
}
if (V.workers) tile(tiles, 'Workers', String(V.workers), V.box_mpps ? fmt(V.box_mpps / V.workers, 2) + ' Mpps a worker, both directions' : '');
if (V.graph_clocks) tile(tiles, 'Clocks a packet', fmt(V.graph_clocks, 0), 'in the graph after the port\'s input node');
if (V.subscribers && V.subscribers.bound) tile(tiles, 'Subscribers', fmt(V.subscribers.bound, 0), 'IPoE, each many flows');

section('Traffic through the box', 'What the generator offered and what came back, a second at a time. A rate is layer 1: the frame, its preamble and the gap between frames, as the wire counts it.');
var g = el('div', {'class': 'grid2'});
main.appendChild(g);
var T = V.charts.throughput;
function col(a, i) { return a.map(function (p) { return [p[0], p[i]]; }); }
var c1 = card(g, 'Upstream, gigabits a second', 'Access to core');
lineChart(c1, [{name: 'Offered', color: '--series-1', points: col(T.up_tx, 1)}, {name: 'Delivered', color: '--series-2', points: col(T.up_rx, 1)}],
          {unit: 'Gb/s', suffix: ' Gb/s', bands: P, label: 'Upstream gigabits a second over the run'});
var c2 = card(g, 'Downstream, gigabits a second', 'Core to access');
lineChart(c2, [{name: 'Offered', color: '--series-1', points: col(T.down_tx, 1)}, {name: 'Delivered', color: '--series-2', points: col(T.down_rx, 1)}],
          {unit: 'Gb/s', suffix: ' Gb/s', bands: P, label: 'Downstream gigabits a second over the run'});
var c3 = card(g, 'Packets a second, millions', 'Delivered, each direction');
lineChart(c3, [{name: 'Upstream', color: '--series-1', points: col(T.up_rx, 2)}, {name: 'Downstream', color: '--series-2', points: col(T.down_rx, 2)}],
          {unit: 'Mpps', suffix: ' Mpps', bands: P, label: 'Millions of packets a second delivered'});
var c4 = card(g, 'Frames the box did not forward, a second', 'By port and cause, from the box\'s own counters; the ports\' missed count is refreshed by VPP every ten seconds, so it steps');
var IF0 = V.charts.interfaces, dropSeries = [];
Object.keys(IF0).sort().forEach(function (n) {
  [['rx_miss', 'missed by the NIC'], ['rx_no_buf', 'no buffer'], ['tx_error', 'not sent']].forEach(function (k) {
    if (IF0[n][k[0]] && IF0[n][k[0]].some(function (p) { return p[1] > 0; }))
      dropSeries.push({name: n + ', ' + k[1], color: SERIES[dropSeries.length % 8], points: IF0[n][k[0]]});
  });
});
if (dropSeries.length) lineChart(c4, dropSeries.slice(0, 8), {unit: 'frames a second', digits: 0, bands: P, label: 'Frames a second the box missed'});
else c4.appendChild(el('div', {'class': 'cap'}, 'None: neither port missed a frame, ran out of buffers or failed to send one.'));

var W = V.charts.workers, wk = Object.keys(W).sort(function (a, b) { return a - b; });
if (wk.length) {
  section('Inside the dataplane', 'Read from VPP\'s own statistics through the run. A worker takes packets in vectors; the fuller its vectors, the nearer it is to its limit, and at 256 it has no room left.');
  var g2 = el('div', {'class': 'grid2'});
  main.appendChild(g2);
  var many = wk.length > 8;
  function fold(src, pick) {
    // More workers than hues: the spread is the story, so the lowest,
    // the mean and the highest stand for them.
    var n = src[wk[0]].length, lo = [], mean = [], hi = [];
    for (var i = 0; i < n; i++) {
      var vals = wk.map(function (k) { return src[k][i] ? src[k][i][1] : null; }).filter(function (v) { return v !== null; });
      if (!vals.length) continue;
      var t = src[wk[0]][i][0];
      lo.push([t, Math.min.apply(null, vals)]); hi.push([t, Math.max.apply(null, vals)]);
      mean.push([t, vals.reduce(function (a, b) { return a + b; }, 0) / vals.length]);
    }
    return [{name: 'Busiest worker', color: '--series-2', points: hi}, {name: 'Mean of ' + wk.length + ' workers', color: '--series-1', points: mean},
            {name: 'Quietest worker', color: '--series-3', points: lo}];
  }
  function per(src) {
    return many ? fold(src) : wk.map(function (k, i) { return {name: 'Worker ' + (k - 1), color: SERIES[i], points: src[k]}; });
  }
  var c5 = card(g2, 'Packets a second by worker, millions', 'Both directions together: how evenly the NIC\'s hash spread the load');
  lineChart(c5, per(W), {unit: 'Mpps', suffix: ' Mpps', bands: P, label: 'Millions of packets a second handled by each worker'});
  var c6 = card(g2, 'Vector size by worker', 'Packets handled in one pass of the graph, 256 at most');
  lineChart(c6, per(V.charts.vectors), {unit: 'packets a vector', suffix: '', digits: 1, bands: P, ymin_top: 16, label: 'Average vector size of each worker'});
  if (V.nodes) {
    var c8 = card(main, 'Clocks a packet by graph node', 'CPU cycles each forwarded packet cost in a node, the dearest first. The input node found ' + fmt(V.input_vector, 2) + ' packets a poll on average: a worker that is not full polls its ports empty between packets and VPP counts those cycles in dpdk-input, so its bar falls as the load rises. Compare runs at the same load.');
    barChart(c8, V.nodes.slice(0, 12).map(function (n) {
      return {name: n.node, value: n.clocks_per_forwarded,
              tip: [{name: 'clocks a forwarded packet', value: fmt(n.clocks_per_forwarded, 1)},
                    {name: 'clocks a packet in the node', value: fmt(n.clocks_per_packet, 1)},
                    {name: 'packets a vector', value: fmt(n.vectors_per_call, 1)},
                    {name: 'share of packets', value: fmt(n.share * 100, 1) + '%'}]};
    }), {digits: 1, label: 'Clocks a packet by graph node'});
  }
}

var hist = last && last.upstream.latency_usec && last.upstream.latency_usec.histogram;
if (hist) {
  section('Latency', 'One probe stream a direction at a thousand packets a second, timed from the generator, through the box and back. A bucket is the count of probes whose delay fell from its floor to the next one.');
  var g3 = el('div', {'class': 'grid2'});
  main.appendChild(g3);
  ['upstream', 'downstream'].forEach(function (d) {
    var l = last[d].latency_usec;
    if (!l || !l.histogram) return;
    var keys = Object.keys(l.histogram).map(Number).sort(function (a, b) { return a - b; });
    var c = card(g3, d.charAt(0).toUpperCase() + d.slice(1) + ', probes by delay', 'Average ' + fmt(l.average, 0) + ' us, most ' + fmt(l.max, 0) + ' us, jitter ' + fmt(l.jitter, 0) + ' us');
    barChart(c, keys.map(function (k) { return {name: 'from ' + fmt(k, 0) + ' us', value: l.histogram[k], color: d === 'upstream' ? '--series-1' : '--series-2',
      tip: [{name: 'probes', value: fmt(l.histogram[k], 0)}]}; }), {digits: 0, left: 110, label: 'Probes by delay, ' + d});
  });
}

section('Every trial', 'Each row is one trial as the generator counted it. Frames are counted on the ports; the probe is one stream a direction counted a frame at a time by its sequence numbers.');
var tc = card(main, 'Trials', null);
table(tc, [{name: 'Trial'}, {name: 'Offered each way', num: 1}, {name: 'Seconds', num: 1}, {name: 'Mpps each way', num: 1},
           {name: 'Lost upstream', num: 1}, {name: 'Loss upstream', num: 1}, {name: 'Lost downstream', num: 1}, {name: 'Loss downstream', num: 1},
           {name: 'Probes lost', num: 1}, {name: 'Generator'}],
  P.map(function (p) {
    var pl = (p.upstream.probe && p.upstream.probe.lost ? p.upstream.probe.lost : 0) + (p.downstream.probe && p.downstream.probe.lost ? p.downstream.probe.lost : 0);
    return [p.name, fmt(p.offered_gbps, 2) + ' Gb/s', fmt(p.seconds, 0), fmt(p.upstream.mpps, 3),
            fmt(p.upstream.lost, 0), pct(p.upstream.loss_ratio), fmt(p.downstream.lost, 0), pct(p.downstream.loss_ratio), fmt(pl, 0),
            p.short ? {flag: 'warning', text: 'short of the rate'} : {flag: 'good', text: 'kept the rate'}];
  }));
if (P.some(function (p) { return p.churn; })) {
  var cc = card(main, 'Subscribers set up and torn down during the trials', 'Other subscribers than the ones carrying traffic, brought up and released while it ran');
  table(cc, [{name: 'Trial'}, {name: 'Asked', num: 1}, {name: 'Bound', num: 1}, {name: 'Released', num: 1}, {name: 'Cycles', num: 1}, {name: 'Slowest bind of a batch', num: 1}],
    P.filter(function (p) { return p.churn; }).map(function (p) {
      return [p.name, fmt(p.churn.asked, 0), fmt(p.churn.bound, 0), fmt(p.churn.released, 0), fmt(p.churn.cycles, 0),
              p.churn.bind_seconds.length ? fmt(Math.max.apply(null, p.churn.bind_seconds), 2) + ' s' : '-'];
    }));
}
if (V.search) {
  var sc = card(main, 'The search', 'Every rate tried for each loss goal, and the full-length trial that confirmed the answer');
  var rows = [];
  V.search.forEach(function (s) {
    s.trials.forEach(function (t) {
      rows.push([s.loss_goal === 0 ? 'zero loss' : fmt(s.loss_goal * 100, 1) + '%', fmt(t.gbps, 2) + ' Gb/s',
                 t.passed ? {flag: 'good', text: 'held'} : t.generator_short ? {flag: 'warning', text: 'the generator could not offer it'} : {flag: 'critical', text: 'lost'}]);
    });
    if (s.confirmed_by) rows.push([s.loss_goal === 0 ? 'zero loss' : fmt(s.loss_goal * 100, 1) + '%', fmt(s.confirmed_by.gbps, 2) + ' Gb/s, confirmed',
                                   s.confirmed_by.passed ? {flag: 'good', text: 'held'} : {flag: 'critical', text: 'lost'}]);
  });
  table(sc, [{name: 'Loss goal'}, {name: 'Rate each way', num: 1}, {name: 'Result'}], rows);
}

if (P.some(function (p) { return p.box; })) {
  section('Three counts of the same frames', 'The generator, the box\'s ports and the box\'s graph each count on their own. A frame the generator sent and the box\'s port never counted was lost before the box; one the box sent and the generator did not count was lost by the generator. A trial whose counts disagree by more than a few frames of other traffic is not the box\'s figure.');
  var xc = card(main, 'Cross-check by trial', null);
  var xr = [];
  P.forEach(function (p) {
    if (!p.box) return;
    [['upstream', 'access0', 'core0'], ['downstream', 'core0', 'access0']].forEach(function (d) {
      var b = p.box, inn = b[d[1]] || {}, out = b[d[2]] || {};
      var sent = p[d[0]].tx, got = p[d[0]].rx;
      var before = sent - (inn.rx_packets || 0) - (inn.rx_miss || 0);
      var after = (out.tx_packets || 0) - got;
      xr.push([p.name, d[0], fmt(sent, 0), fmt(inn.rx_packets, 0), fmt(inn.rx_miss, 0), fmt(out.tx_packets, 0), fmt(got, 0),
               fmt(before, 0), fmt(after, 0)]);
    });
  });
  table(xc, [{name: 'Trial'}, {name: 'Direction'}, {name: 'Generator sent', num: 1}, {name: 'Box port received', num: 1}, {name: 'Box port missed', num: 1},
             {name: 'Box port sent', num: 1}, {name: 'Generator received', num: 1}, {name: 'Unaccounted before the box', num: 1}, {name: 'Unaccounted after the box', num: 1}], xr);
}

section('What was under test', 'A figure belongs to all of this, not to the software alone.');
var g4 = el('div', {'class': 'grid2'});
main.appendChild(g4);
function facts(parent, title, pairs) {
  var c = card(parent, title, null);
  table(c, [{name: 'Fact'}, {name: 'Value'}], pairs.filter(function (p) { return p[1] !== undefined && p[1] !== null && p[1] !== ''; }));
}
var n = V.node, bc = V.box_context || {};
facts(g4, 'The box', [['CPU', n.cpu_model], ['Sockets, cores a socket, threads a core', [n.sockets, n.cores_per_socket, n.threads_per_core].join(', ')],
  ['Kernel', n.kernel], ['CPUs of the user plane', bc.cpus], ['Workers', V.workers], ['Isolation', n.isolation], ['Frequency governor', n.governor],
  ['VPP', bc.vpp_version], ['osvbng', V.commit], ['Packet buffers', bc.packet_buffers]].concat((n.nics || []).map(function (x) {
    return ['Port ' + x.pci, (x.device || '') + ', NUMA ' + x.numa + ', PCIe ' + (x.link_now ? x.link_now.join(' ') : '?') + ' of ' + (x.link_capable ? x.link_capable.join(' ') : '?')]; })));
var gn = V.generator_node || {}, ge = V.generator || {};
facts(g4, 'The generator and the traffic', [['Generator', 'TRex ' + (ge.trex || '')], ['Generator CPU', gn.cpu_model], ['Generator cores', ge.cores],
  ['Subscribers', V.subscribers.bound], ['Addresses', V.subscribers.first + ' to ' + V.subscribers.last], ['Lease', V.subscribers.lease_seconds ? V.subscribers.lease_seconds + ' s' : null],
  ['Mix', (V.spec.mix || 'imix') === 'imix' ? '7 of 64, 4 of 594, 1 of 1518 octets, on the core side (custom IMIX, rfc6985)' : V.spec.mix + ' octets'],
  ['Mean frame, core and access side', V.streams.mean_frame_core + ' and ' + V.streams.mean_frame_access + ' octets'],
  ['Flows', 'far address and UDP port random in every packet'], ['Streams a direction', V.streams.per_direction],
  ['Access circuit', 'IPoE, tags ' + (V.spec.vlans || [200]).join('.')]]);

var foot = el('footer', {}, 'Generated from the run\'s result file, which is embedded in this page (the script element with id "data").');
main.appendChild(foot);
})();
</script>
</body>
</html>
'''


def main():
    result = json.load(open(sys.argv[1]))
    view = summarise(result)
    data = json.dumps(view).replace('</', '<\\/')
    page = PAGE.replace('__TITLE__', html.escape(view['name'])).replace('__DATA__', data)
    open(sys.argv[2], 'w').write(page)


if __name__ == '__main__':
    main()
