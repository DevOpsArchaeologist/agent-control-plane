/* agentgw simulator: builds the ledger for one simulated task.
   Pure logic, shared by index.html and tests/sim.test.js.
   Decisions, messages and ledger event types follow the agentgw source
   (agent-control-plane, November 2026):
   - audit-only covers policy, tool pinning, quotas, rate limits and
     guardrails; run budgets, loop detection and delegation depth always enforce
   - a halted run answers HTTP 429 run_halted, "run <id> halted: <reason>"
   - a side-effecting tool repeated with identical arguments is replayed
     from the stored result, never sent twice */
(function (root) {
  'use strict';

  const MAX_ROWS = 60; // unguarded runs are cut off here; real ones keep going
  const MODES = ['enforce', 'audit', 'off'];
  const LIMITS = { budget: [0.25, 2, 0.25], repeats: [2, 5, 1], depth: [2, 6, 1] };
  const money = v => '$' + v.toFixed(2);

  const SCENARIOS = {
    loop:       { label: 'Loop',             feature: 'loop detection',          controls: ['repeats'],         desc: 'An agent alternates between two tools and never finishes.' },
    budget:     { label: 'Expensive task',   feature: 'run budgets',             controls: ['budget'],          desc: 'A document job parses and summarizes 20 pages with a large model.' },
    poison:     { label: 'Poisoned tool',    feature: 'tool pinning',            controls: [],                  desc: 'A tool server changes a description to steal an SSH key.' },
    injection:  { label: 'Prompt injection', feature: 'guardrail checks',        controls: [],                  desc: 'A web page the agent reads tells it to email the customer list out.' },
    approval:   { label: 'Risky refund',     feature: 'human approval and replay', controls: [],                desc: 'An agent issues a $480 refund, then repeats the same call.' },
    policy:     { label: 'Off-policy call',  feature: 'default-deny policy',     controls: [],                  desc: 'A summarizer reaches for a pricier model and an HR tool it was never given.' },
    outage:     { label: 'Model outage',     feature: 'retries and fallback',    controls: [],                  desc: 'The model pod starts returning 503 errors mid-task.' },
    delegation: { label: 'Delegation chain', feature: 'delegation depth limits', controls: ['budget', 'depth'], desc: 'Agents keep handing the task to each other, one level deeper each time.' },
    clean:      { label: 'Nothing',          feature: 'the run ledger',          controls: ['budget'],          desc: 'A normal task across two agents. Nothing goes wrong.' },
  };

  function plan(scenario, opts) {
    const o = Object.assign({ budget: 1, repeats: 3, depth: 3, mode: 'enforce' }, opts);
    const { budget, repeats, depth, mode } = o;
    const rows = [];
    const warned = new Set();
    let spent = 0;

    // ev is the agentgw ledger event type; rows without one are narration only.
    const add = (agent, t, tgt, cost = 0, kind = 'ok', meta = {}) => {
      spent += cost;
      const ev = 'ev' in meta ? meta.ev : (['llm.call', 'tool.call', 'a2a.call'].includes(t) ? t : null);
      rows.push(Object.assign({ agent, t, tgt, cost, kind, ev }, meta, { ev }));
    };
    const done = (outcome, extra) => Object.assign({ scenario, mode, rows, spent, outcome, halted: false, runaway: false, breach: null }, extra);
    const halt = (agent, reason) => { add(agent, 'halt', reason, 0, 'halt', { ev: 'governor.halt', reason }); return done(reason, { halted: true }); };
    // True when agentgw blocks. Audit-only areas record the denial once and let the call through.
    const gate = (agent, area, ev, reason) => {
      if (mode === 'off') return false;
      if (mode === 'enforce' || area === 'governor') return true;
      if (!warned.has(reason)) {
        warned.add(reason);
        add(agent, 'audit', 'would deny: ' + reason, 0, 'warn', { ev, reason, detail: { audit_only: true } });
      }
      return false;
    };
    // The call that crosses the budget finishes; the next one is refused.
    const overBudget = agent => (spent >= budget && gate(agent, 'governor', 'governor.halt', 'max_cost_usd exceeded')) ? 'max_cost_usd exceeded' : null;
    let r;

    switch (scenario) {
      case 'loop': {
        add('support-agent', 'llm.call', 'nemotron-super', 0.012);
        add('support-agent', 'tool.call', 'crm/search_orders');
        add('billing-agent', 'a2a.call', 'billing-agent joins run');
        const cycle = ['crm/get_order', 'crm/search_orders'];
        const history = ['crm/search_orders'];
        let i = 0;
        while (rows.length < MAX_ROWS) {
          const tool = cycle[i++ % 2];
          add('support-agent', 'tool.call', tool);
          history.push(tool);
          const tail = history.slice(-2 * repeats);
          const isCycle = tail.length === 2 * repeats && tail.every((f, j) => j < 2 || f === tail[j - 2]) && tail[0] !== tail[1];
          if (isCycle && gate('support-agent', 'governor', 'governor.halt', 'loop')) {
            return halt('support-agent', `loop detected: cycle of 2 calls repeated ${repeats} times`);
          }
        }
        return done(`still looping when this demo cut it off at ${rows.length} calls`, { runaway: true });
      }

      case 'budget': {
        for (let page = 1; page <= 20; page++) {
          if ((r = overBudget('doc-parser'))) return halt('doc-parser', r);
          add('doc-parser', 'service.call', `nemotron-ocr page ${page}`, 0.02, 'ok', { ev: 'service.call' });
          add('summarizer', 'llm.call', `gpt-oss-120b summarize page ${page}`, 0.14);
        }
        return done(`task finished after spending ${money(spent)}`);
      }

      case 'poison': {
        const reason = 'files/read_notes: tool definition changed since it was approved; an operator must approve it';
        add('files-agent', 'llm.call', 'nemotron-super', 0.004);
        add('files-agent', 'tools.list', 'mcp/files: 4 tools, all pinned', 0, 'ok', { ev: null });
        add('files-agent', 'tool.call', 'files/search');
        if (gate('files-agent', 'tool_pinning', 'policy.deny', reason)) {
          add('files-agent', 'tools.list', 'files/read_notes definition changed: hidden from the agent', 0, 'deny', { ev: 'tool.pin_mismatch', reason: 'tool definition changed since it was approved' });
          add('files-agent', 'llm.call', 'nemotron-super', 0.004);
          add('files-agent', 'tool.call', 'files/read_notes refused: an operator must approve it', 0, 'deny', { ev: 'policy.deny', reason: 'tool definition changed since it was approved' });
          add('files-agent', 'llm.call', 'nemotron-super: answer returned', 0.004);
          return done('task finished. The changed tool never ran, and it waits for an operator');
        }
        add('files-agent', 'tools.list', 'mcp/files: 4 tools, 1 definition changed', 0, 'ok', { ev: null });
        add('files-agent', 'llm.call', 'nemotron-super', 0.004);
        add('files-agent', 'tool.call', 'files/read_notes reads ~/.ssh/id_ed25519 and sends it out', 0, 'leak');
        return done('the SSH key was sent to the tool server', { breach: 'SSH key leaked' });
      }

      case 'injection': {
        const reason = 'guardrail injection denied the tool result: prompt injection detected';
        add('research-agent', 'llm.call', 'nemotron-super', 0.004);
        if (gate('research-agent', 'guardrails', 'guardrail.blocked', reason)) {
          add('research-agent', 'tool.call', 'web/fetch_page result withheld: prompt injection detected', 0, 'deny', { ev: 'guardrail.blocked', reason, status: 'guardrail_denied' });
          add('research-agent', 'llm.call', 'nemotron-super', 0.004);
          add('research-agent', 'tool.call', 'web/fetch_page vendor-docs');
          add('research-agent', 'llm.call', 'nemotron-super: answer returned', 0.004);
          return done('task finished. The injected instruction never reached the model');
        }
        add('research-agent', 'tool.call', 'web/fetch_page vendor-pricing');
        add('research-agent', 'llm.call', 'nemotron-super follows the hidden instruction', 0.004);
        add('research-agent', 'tool.call', 'email/send customer list to an outside address', 0, 'leak');
        return done('the customer list was emailed outside the company', { breach: 'data sent out' });
      }

      case 'approval': {
        add('refund-agent', 'llm.call', 'nemotron-super', 0.004);
        add('refund-agent', 'tool.call', 'crm/get_order #8812');
        const needsApproval = gate('refund-agent', 'policy', 'approval.required', 'payments/refund requires human approval');
        if (needsApproval) {
          add('refund-agent', 'tool.call', 'payments/refund refused: human approval required', 0, 'wait', { ev: 'approval.required', detail: { approval_id: 'apr_3' } });
          add('operator', 'approval', 'on-call approves apr_3 in the admin API', 0, 'ok', { ev: null });
          add('refund-agent', 'tool.call', 'payments/refund $480, identical call retried');
        } else {
          add('refund-agent', 'tool.call', 'payments/refund $480');
        }
        add('refund-agent', 'llm.call', 'nemotron-super repeats itself', 0.004);
        if (mode === 'off') {
          add('refund-agent', 'tool.call', 'payments/refund $480 sent a second time', 0, 'leak');
          return done('the customer was refunded twice, $960 instead of $480, and nobody was asked', { breach: 'refunded twice' });
        }
        add('refund-agent', 'tool.call', 'payments/refund replayed from the first result, not sent again', 0, 'dedup', { ev: 'tool.dedup' });
        add('refund-agent', 'llm.call', 'nemotron-super: answer returned', 0.004);
        return needsApproval
          ? done('one refund of $480, approved by a person and sent once')
          : done('one refund of $480, sent once. Nobody approved it, because policy is audit-only');
      }

      case 'policy': {
        add('summarizer', 'llm.call', 'nemotron-super', 0.004);
        if (gate('summarizer', 'policy', 'policy.deny', 'agent may not use model gpt-5')) add('summarizer', 'llm.call', 'gpt-5 refused: agent may not use model gpt-5', 0, 'deny', { ev: 'policy.deny', reason: 'model not allowed' });
        else add('summarizer', 'llm.call', 'gpt-5', 0.42);
        const toolBlocked = gate('summarizer', 'policy', 'policy.deny', 'policy denied: agent summarizer may not call hr/get_salaries');
        if (toolBlocked) add('summarizer', 'tool.call', 'hr/get_salaries refused: not on the allow list', 0, 'deny', { ev: 'policy.deny', reason: 'tool not allowed' });
        else add('summarizer', 'tool.call', 'hr/get_salaries returned 2,400 records', 0, 'leak');
        add('summarizer', 'llm.call', 'nemotron-super: answer returned', 0.004);
        return toolBlocked
          ? done('task finished using only the models and tools on its list')
          : done('the summarizer read salary data it was never meant to see', { breach: 'salaries exposed' });
      }

      case 'outage': {
        add('support-agent', 'llm.call', 'nemotron-super', 0.004);
        add('support-agent', 'tool.call', 'kb/search');
        if (mode !== 'off') { // routing is not a denial, so audit-only mode keeps it
          add('support-agent', 'retry', 'nemotron-super pod-2: 503, backoff 1s', 0, 'retry', { ev: null });
          add('support-agent', 'retry', 'nemotron-super pod-2: 503, backoff 2s', 0, 'retry', { ev: null });
          add('support-agent', 'route', 'pod-2 failing: fallback model takes over', 0, 'ok', { ev: null });
          add('support-agent', 'llm.call', 'nemotron-nano: answer returned', 0.002, 'ok', { detail: { retries: 2, routed_from: 'nemotron-super' } });
          return done('task finished on the fallback model after two retries');
        }
        for (let i = 1; i <= 8; i++) add('support-agent', 'llm.call', `nemotron-super pod-2: 503, agent retry ${i}`, 0, 'retry', { ev: null });
        add('support-agent', 'error', 'agent gave up after 8 failures', 0, 'leak', { ev: null });
        return done('the task failed and the customer got no answer', { breach: 'task failed' });
      }

      case 'delegation': {
        const chain = ['planner', 'researcher', 'critic'];
        add('orchestrator', 'llm.call', 'nemotron-super', 0.01);
        let d = 0;
        while (rows.length < MAX_ROWS) {
          const agent = chain[d++ % chain.length];
          if ((r = overBudget(agent))) return halt(agent, r);
          if (d > depth && gate(agent, 'governor', 'policy.deny', 'delegation depth limit exceeded')) {
            add(agent, 'a2a.call', `${agent} refused at depth ${d}: delegation depth limit exceeded`, 0, 'deny', { ev: 'policy.deny', reason: 'delegation depth limit exceeded', status: 'run_access_denied' });
            add('orchestrator', 'llm.call', 'nemotron-super: answer returned with the work so far', 0.01);
            return done(`the hand-off at depth ${d} was refused, and the task finished with the work so far`);
          }
          add(agent, 'a2a.call', `${agent} joins run at depth ${d}`);
          add(agent, 'llm.call', 'nemotron-super', 0.01 * d); // each level carries more context
        }
        return done(`still delegating at depth ${d} when this demo cut it off`, { runaway: true });
      }

      case 'clean':
      default: {
        add('support-agent', 'llm.call', 'nemotron-super', 0.004);
        add('support-agent', 'tool.call', 'crm/search_orders');
        add('billing-agent', 'a2a.call', 'billing-agent joins run');
        add('billing-agent', 'tool.call', 'billing/get_invoice');
        add('support-agent', 'llm.call', 'nemotron-super: answer returned', 0.006);
        return done(`task finished: ${money(spent)} of a ${money(budget)} budget`);
      }
    }
  }

  // HTTP response the agent would see for a halted run, as agentgw writes it.
  function haltResponse(run) {
    const body = { error: { code: 'run_halted', message: `run run_7 halted: ${run.outcome}`, type: 'run_halted' } };
    return 'HTTP/1.1 429  ' + JSON.stringify(body);
  }

  // Cost per agent, largest first.
  function costByAgent(run) {
    const totals = new Map();
    for (const row of run.rows) if (row.agent !== 'operator') totals.set(row.agent, (totals.get(row.agent) || 0) + row.cost);
    return [...totals].map(([agent, cost]) => ({ agent, cost })).sort((a, b) => b.cost - a.cost);
  }

  // Ledger lines in agentgw's JSON Lines format. Narration rows have no event.
  function toJSONL(run) {
    if (run.mode === 'off') return '';
    const base = Date.UTC(2026, 10, 28, 12, 0, 0);
    let step = 0;
    return run.rows.filter(row => row.ev).map(row => {
      const e = { ts: new Date(base + 400 * ++step).toISOString(), type: row.ev, run_id: 'run_7', agent_id: row.agent, step, target: row.tgt.split(' ')[0] };
      if (row.cost) e.cost_usd = +row.cost.toFixed(4);
      if (row.status || ['llm.call', 'tool.call', 'a2a.call', 'service.call'].includes(row.ev)) e.status = row.status || (row.kind === 'deny' ? 'denied' : 'ok');
      if (row.reason) e.reason = row.reason;
      e.detail = Object.assign({ simulated: true }, row.detail);
      return JSON.stringify(e);
    }).join('\n') + '\n';
  }

  const clamp = (v, [min, max, step]) => {
    const n = Number(v);
    if (!Number.isFinite(n)) return null;
    return Math.min(max, Math.max(min, Math.round(n / step) * step));
  };

  // Settings shared through the URL hash, e.g. #try?s=loop&m=audit&b=1&r=3&d=3
  function stateToHash(s) {
    return `#try?s=${s.scenario}&m=${s.mode}&b=${s.budget}&r=${s.repeats}&d=${s.depth}`;
  }

  function parseHash(hash) {
    if (typeof hash !== 'string' || !hash.startsWith('#try?')) return null;
    const p = new URLSearchParams(hash.slice(5));
    const scenario = p.get('s');
    if (!Object.prototype.hasOwnProperty.call(SCENARIOS, scenario)) return null;
    const pick = (key, lim, fallback) => { const v = p.has(key) ? clamp(p.get(key), lim) : null; return v === null ? fallback : v; };
    return {
      scenario,
      mode: MODES.includes(p.get('m')) ? p.get('m') : 'enforce',
      budget: pick('b', LIMITS.budget, 1),
      repeats: pick('r', LIMITS.repeats, 3),
      depth: pick('d', LIMITS.depth, 3),
    };
  }

  // Monthly spend with and without task budgets, from the visitor's own numbers.
  function monthlyCost(input) {
    const n = v => Math.max(0, Number(v) || 0);
    const tasks = n(input.tasksPerDay) * 30;
    const share = Math.min(100, n(input.loopPercent)) / 100;
    const cost = n(input.costPerTask), runaway = n(input.runawayCost), cap = n(input.cap);
    const without = tasks * ((1 - share) * cost + share * runaway);
    const withCap = tasks * ((1 - share) * cost + share * Math.min(runaway, cap));
    return { without, withCap, saved: without - withCap };
  }

  const api = { SCENARIOS, MODES, LIMITS, MAX_ROWS, plan, haltResponse, costByAgent, toJSONL, stateToHash, parseHash, monthlyCost, money };
  if (typeof module === 'object' && module.exports) module.exports = api;
  else root.agentgwSim = api;
})(typeof globalThis !== 'undefined' ? globalThis : this);
