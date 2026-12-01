const runButton = document.querySelector("#demo-run");
const output = document.querySelector("#demo-output");
const status = document.querySelector("#demo-status");

let selectedScenario = "loop";

const scenarios = {
  loop: [
    ["›", "Run run_7f3a started", "ok"],
    ["›", "model: nemotron-super-vl", "ok"],
    ["›", "tool: kdbx/run_query allowed", "ok"],
    ["›", "repeat detector: A → B → A", "deny"],
    ["›", "Run halted: loop detected", "deny"],
  ],
  budget: [
    ["›", "Run run_budget started", "ok"],
    ["›", "budget: $0.40 of $1.00", "ok"],
    ["›", "model call: $0.38", "ok"],
    ["›", "budget: $0.78 of $1.00", "ok"],
    ["›", "next call refused: max_cost_usd", "deny"],
  ],
  tool: [
    ["›", "Run run_tool started", "ok"],
    ["›", "tool definition fingerprinted", "ok"],
    ["›", "description changed since approval", "deny"],
    ["›", "MCP call hidden by policy", "deny"],
    ["›", "Run halted: tool pin mismatch", "deny"],
  ],
};

document.querySelectorAll(".scenario").forEach((button) => {
  button.addEventListener("click", () => {
    document.querySelectorAll(".scenario").forEach((item) => item.classList.remove("active"));
    button.classList.add("active");
    selectedScenario = button.dataset.scenario;
  });
});

runButton?.addEventListener("click", () => {
  output.innerHTML = "";
  status.textContent = "running";
  runButton.disabled = true;

  scenarios[selectedScenario].forEach(([prefix, text, kind], index) => {
    window.setTimeout(() => {
      const line = document.createElement("p");
      line.innerHTML = `<span>${prefix}</span> <span class="${kind}">${text}</span>`;
      output.appendChild(line);
      if (index === scenarios[selectedScenario].length - 1) {
        status.textContent = "halted";
        runButton.disabled = false;
        runButton.textContent = "Run again";
      }
    }, index * 420);
  });
});

document.querySelector(".nav-toggle")?.addEventListener("click", (event) => {
  const button = event.currentTarget;
  const expanded = button.getAttribute("aria-expanded") === "true";
  button.setAttribute("aria-expanded", String(!expanded));
  document.querySelector(".nav-links")?.classList.toggle("open", !expanded);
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
