# Demo

The 90-second agentgw demo video: three architecture slides, then a terminal
walkthrough recorded with [VHS](https://github.com/charmbracelet/vhs). It
runs a real agentgw build against stand-in servers, so it needs no GPUs,
models or API keys.

What it shows:

1. One user request flowing through five agents (orchestrator, query
   refiner, doc parser, Text2SQL, summarizer) to NVIDIA NIM models
   (gpt-oss-120b, Nemotron 3.5 Super, Nemotron Super 49B), NIM document AI
   (Nemotron OCR, page elements, table structure), an OpenAI model
   (gpt-5-mini, with PII masked) and MCP tools (KDB-X, Tavily). Calls
   outside an agent's policy are denied, and cost is tallied per agent.
2. An agent stuck alternating between two tools, stopped.
3. A task with a $1.00 budget, stopped on the call after it crosses.
4. A tool server that rewrites a tool description, blocked by tool pinning.

## Files

- `fake_upstreams.py`: stand-in chat API (18001), MCP servers (18002),
  peer agents (18003) and document AI services (18004).
- `demo.yaml`: agentgw config with the agents, models, services and tools.
- `demo-lib.sh`: the commands used on screen (`flow_demo`, `run_cost`,
  `loop_demo`, `budget_demo`, `list_tools`, `compromise_server`,
  `call_tool`, `review_tools`, `restore_server`, `ledger`).
- `demo.tape`: the VHS script for the terminal part.
- `slides/`: the architecture slides, as HTML.
- `compose.sh`: renders the slides and joins everything into one video.

## Record

```bash
brew install vhs        # also installs ffmpeg and ttyd; needs Google Chrome
make demo-video         # writes demo/out/demo.mp4 and demo/out/demo.gif
```

## Run it by hand

```bash
make build
export DEMO_DIR=$PWD/demo AGENTGW_BIN=$PWD/bin/agentgw
source demo/demo-lib.sh
demo_up
flow_demo
run_cost run_7f3a
demo_down
```

The published video is on the [agentgw website](https://devopsarchaeologist.github.io/agentgw/#demo).
