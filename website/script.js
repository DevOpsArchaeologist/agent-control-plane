(() => {
  const sim = window.agentgwSim;
  if (!sim) return;

  const $ = (id) => document.getElementById(id);
  const form = $("sim-form");
  if (!form) return;
  const log = $("sim-log");
  const sliders = {
    budget: [$("sim-budget"), $("sim-budget-out"), (v) => sim.money(+v)],
    repeats: [$("sim-repeats"), $("sim-repeats-out"), (v) => `${v} repeats`],
    depth: [$("sim-depth"), $("sim-depth-out"), (v) => `${v} levels`],
  };
  let timer = null;
  let lastRun = null;

  const state = () => ({
    scenario: form.elements.scenario.value,
    mode: form.elements.mode.value,
    budget: +sliders.budget[0].value,
    repeats: +sliders.repeats[0].value,
    depth: +sliders.depth[0].value,
  });

  function syncControls() {
    const scenario = sim.SCENARIOS[form.elements.scenario.value];
    for (const [key, [input, output, format]] of Object.entries(sliders)) {
      output.textContent = format(input.value);
      input.closest("[data-control]").hidden = !scenario.controls.includes(key);
    }
    $("sim-desc").textContent = `${scenario.desc} Shows ${scenario.feature}.`;
  }
  form.addEventListener("input", syncControls);

  const eventLabels = {
    halt: "halted",
    deny: "refused",
    leak: "harm",
    warn: "logged",
    wait: "waiting",
    retry: "retry",
    dedup: "replayed",
  };
  function rowElement(row, index) {
    const item = document.createElement("li");
    if (row.kind !== "ok") item.className = row.kind;
    item.title = row.agent;
    const result = row.kind in eventLabels
      ? eventLabels[row.kind]
      : row.cost ? (row.cost < 0.01 ? `$${row.cost.toFixed(3)}` : sim.money(row.cost)) : "ok";
    const resultClass = row.kind === "ok" && !row.cost ? "ok" : "cost";
    for (const [className, text] of [
      ["n", index + 1],
      ["t", row.t],
      ["tgt", row.tgt],
      [resultClass, result],
    ]) {
      const span = document.createElement("span");
      span.className = className;
      span.textContent = text;
      item.appendChild(span);
    }
    return item;
  }

  function setTile(id, text, tone = "") {
    const element = $(id);
    element.textContent = text;
    element.className = tone;
  }

  function showVerdict(run, settings) {
    const otherMode = settings.mode === "off" ? "enforce" : "off";
    const other = sim.plan(settings.scenario, { ...settings, mode: otherMode });
    const harmful = (result) => result.breach || result.runaway;
    const calls = (result) => result.rows.filter((row) => row.kind !== "halt").length;
    const excess = run.runaway ? "+" : "";
    setTile("v-calls", `${calls(run)}${excess}`);
    setTile("v-cost", `${sim.money(run.spent)}${excess}`, harmful(run) ? "bad" : "");
    setTile("v-outcome", run.breach || (run.halted ? "stopped" : run.runaway ? "still running" : "finished"), harmful(run) ? "bad" : "good");
    setTile("v-other", other.breach || (other.runaway ? `${calls(other)}+ calls` : sim.money(other.spent)), harmful(other) ? "bad" : "good");
    $("v-other-label").textContent = otherMode === "off" ? "with agentgw off" : "with agentgw enforcing";
    $("sim-verdict").hidden = false;

    const costs = sim.costByAgent(run);
    const maxCost = Math.max(...costs.map((part) => part.cost), 1e-9);
    const agentBox = $("sim-agents");
    agentBox.replaceChildren(Object.assign(document.createElement("div"), {
      className: "heading",
      textContent: "Cost by agent",
    }));
    for (const part of costs) {
      const row = document.createElement("div");
      row.className = "row";
      const name = Object.assign(document.createElement("span"), { textContent: part.agent });
      const bar = Object.assign(document.createElement("span"), { className: "bar" });
      const fill = document.createElement("i");
      fill.style.width = `${(100 * part.cost / maxCost).toFixed(1)}%`;
      bar.appendChild(fill);
      const value = Object.assign(document.createElement("span"), {
        className: "value",
        textContent: sim.money(part.cost),
      });
      row.append(name, bar, value);
      agentBox.appendChild(row);
    }
    agentBox.hidden = false;

    const warnings = run.rows.filter((row) => row.kind === "warn").length;
    const prefix = { enforce: "agentgw: ", audit: "agentgw audit-only: ", off: "No gateway: " }[settings.mode];
    let response = run.halted ? sim.haltResponse(run) : `${prefix}${run.outcome}.`;
    if (warnings) response += ` It recorded ${warnings} decision${warnings > 1 ? "s" : ""} it would deny, and let ${warnings > 1 ? "those calls" : "that call"} through.`;
    else if (settings.mode === "audit") response += " Budgets, loop detection and delegation depth always enforce, even in audit-only mode.";
    $("sim-result").textContent = response;
    $("sim-result").hidden = false;
    $("sim-state").textContent = run.halted ? "halted" : run.runaway ? "runaway" : run.breach ? "harm done" : "finished";
    $("sim-tools").hidden = false;
    $("sim-tools-msg").textContent = "";
  }

  function run(settings) {
    clearInterval(timer);
    const result = sim.plan(settings.scenario, settings);
    lastRun = { result, settings };
    log.replaceChildren();
    for (const id of ["sim-verdict", "sim-agents", "sim-result", "sim-tools"]) $(id).hidden = true;
    const modeNote = { enforce: "", audit: " · audit only", off: " · no gateway" }[settings.mode];
    $("sim-head").textContent = `ledger · run_7 · budget ${sim.money(settings.budget)}${modeNote}`;
    $("sim-state").textContent = "running";
    history.replaceState(null, "", sim.stateToHash(settings));

    const finish = () => showVerdict(result, settings);
    if (matchMedia("(prefers-reduced-motion: reduce)").matches) {
      result.rows.forEach((row, index) => log.appendChild(rowElement(row, index)));
      finish();
      return;
    }
    let index = 0;
    timer = setInterval(() => {
      log.appendChild(rowElement(result.rows[index], index));
      log.scrollTop = log.scrollHeight;
      if (++index >= result.rows.length) {
        clearInterval(timer);
        finish();
      }
    }, 90);
  }

  form.addEventListener("submit", (event) => {
    event.preventDefault();
    run(state());
  });

  $("sim-copy").addEventListener("click", async () => {
    const url = `${location.href.split("#")[0]}${sim.stateToHash(lastRun.settings)}`;
    try {
      await navigator.clipboard.writeText(url);
      $("sim-tools-msg").textContent = "Link copied.";
    } catch {
      $("sim-tools-msg").textContent = url;
    }
  });

  $("sim-download").addEventListener("click", () => {
    if (lastRun.settings.mode === "off") {
      $("sim-tools-msg").textContent = "With agentgw off there is no ledger: nothing recorded this run.";
      return;
    }
    const blob = new Blob([sim.toJSONL(lastRun.result)], { type: "application/x-ndjson" });
    const link = Object.assign(document.createElement("a"), {
      href: URL.createObjectURL(blob),
      download: `agentgw-run_7-${lastRun.settings.scenario}-${lastRun.settings.mode}.jsonl`,
    });
    document.body.appendChild(link);
    link.click();
    link.remove();
    window.setTimeout(() => URL.revokeObjectURL(link.href), 1000);
    $("sim-tools-msg").textContent = "Simulated ledger downloaded.";
  });

  const shared = sim.parseHash(location.hash);
  if (shared) {
    form.elements.scenario.value = shared.scenario;
    form.elements.mode.value = shared.mode;
    for (const key of ["budget", "repeats", "depth"]) sliders[key][0].value = shared[key];
  }
  syncControls();
  if (shared) {
    $("try").scrollIntoView();
    run(shared);
  }
})();

const calcForm = document.querySelector("#calc-form");
if (calcForm) {
  const currency = new Intl.NumberFormat("en-US", {
    style: "currency",
    currency: "USD",
    maximumFractionDigits: 0,
  });
  const calculateMonthlyCost = () => {
    const result = window.agentgwSim.monthlyCost({
      tasksPerDay: document.querySelector("#c-tasks").value,
      costPerTask: document.querySelector("#c-cost").value,
      loopPercent: document.querySelector("#c-share").value,
      runawayCost: document.querySelector("#c-runaway").value,
      cap: document.querySelector("#c-cap").value,
    });
    document.querySelector("#c-out-without").textContent = currency.format(result.without);
    document.querySelector("#c-out-with").textContent = currency.format(result.withCap);
    document.querySelector("#c-out-saved").textContent = currency.format(result.saved);
  };
  calcForm.addEventListener("input", calculateMonthlyCost);
  calcForm.addEventListener("submit", (event) => event.preventDefault());
  calculateMonthlyCost();
}

document.querySelector(".nav-toggle")?.addEventListener("click", (event) => {
  const button = event.currentTarget;
  const expanded = button.getAttribute("aria-expanded") === "true";
  button.setAttribute("aria-expanded", String(!expanded));
  document.querySelector(".nav-links")?.classList.toggle("open", !expanded);
});

document.querySelectorAll(".nav-links a").forEach((link) => {
  link.addEventListener("click", () => {
    const button = document.querySelector(".nav-toggle");
    button?.setAttribute("aria-expanded", "false");
    document.querySelector(".nav-links")?.classList.remove("open");
  });
});

document.addEventListener("keydown", (event) => {
  if (event.key !== "Escape") return;
  const button = document.querySelector(".nav-toggle");
  button?.setAttribute("aria-expanded", "false");
  document.querySelector(".nav-links")?.classList.remove("open");
});

const consoleDemo = document.querySelector(".console-demo");
consoleDemo?.addEventListener("click", (event) => {
  const button = event.target.closest("[data-demo-action]");
  if (!button) return;

  const action = button.dataset.demoAction;
  const message = document.querySelector("#console-demo-message");
  if (action === "reset") {
    for (const [name, label] of [["approve", "Waiting"], ["halt", "Running"]]) {
      const status = consoleDemo.querySelector(`[data-demo-status="${name}"]`);
      const actionButton = consoleDemo.querySelector(`[data-demo-action="${name}"]`);
      status.textContent = label;
      status.classList.remove("is-complete");
      actionButton.disabled = false;
      actionButton.textContent = name === "approve" ? "Approve sample call" : "Halt sample run";
    }
    message.textContent = "Demo reset. Actions are simulated in this browser and do not affect a live gateway.";
    return;
  }

  const status = consoleDemo.querySelector(`[data-demo-status="${action}"]`);
  const result = action === "approve" ? "Approved · demo" : "Halted · demo";
  status.textContent = result;
  status.classList.add("is-complete");
  button.disabled = true;
  button.textContent = action === "approve" ? "Approved" : "Run halted";
  message.textContent = `${result}. No live gateway was contacted.`;
});

const codeExamples = {
  python: `<span class="code-comment"># Use the OpenAI SDK with agentgw</span>
<span class="code-key">from</span> openai <span class="code-key">import</span> OpenAI

client = OpenAI(
    base_url=<span class="code-string">"http://agentgw:8080/v1"</span>,
    api_key=AGENT_TOKEN,
)

response = client.chat.completions.create(
    model=<span class="code-string">"nemotron-super-vl"</span>,
    messages=[{<span class="code-string">"role"</span>: <span class="code-string">"user"</span>, <span class="code-string">"content"</span>: <span class="code-string">"Research this task"</span>}],
    extra_headers={<span class="code-string">"X-Agent-Run-ID"</span>: run_id},
)`,
  node: `<span class="code-comment">// Use the OpenAI Node.js SDK with agentgw</span>
<span class="code-key">import</span> OpenAI <span class="code-key">from</span> "openai";

<span class="code-key">const</span> client = <span class="code-key">new</span> OpenAI({
  baseURL: <span class="code-string">"http://agentgw:8080/v1"</span>,
  apiKey: process.env.AGENT_TOKEN,
});

<span class="code-key">const</span> response = await client.chat.completions.create({
  model: <span class="code-string">"nemotron-super-vl"</span>,
  messages: [{ role: <span class="code-string">"user"</span>, content: <span class="code-string">"Research this task"</span> }],
}, { headers: { <span class="code-string">"X-Agent-Run-ID"</span>: runId } });`,
  curl: `<span class="code-comment"># Call agentgw with an authenticated agent and run ID</span>
curl http://agentgw:8080/v1/chat/completions \
  -H <span class="code-string">"Authorization: Bearer $AGENT_TOKEN"</span> \
  -H <span class="code-string">"X-Agent-Run-ID: run_7f3a"</span> \
  -H <span class="code-string">"Content-Type: application/json"</span> \
  -d <span class="code-string">'{
    "model": "nemotron-super-vl",
    "messages": [{"role":"user","content":"Research this task"}]
  }'</span>`,
};

document.querySelectorAll(".code-tab").forEach((tab) => {
  tab.addEventListener("click", () => {
    document.querySelectorAll(".code-tab").forEach((item) => {
      item.classList.remove("active");
      item.setAttribute("aria-selected", "false");
    });
    tab.classList.add("active");
    tab.setAttribute("aria-selected", "true");
    document.querySelector("#code-block code").innerHTML = codeExamples[tab.dataset.code];
  });
});
