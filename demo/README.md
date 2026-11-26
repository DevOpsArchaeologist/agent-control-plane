# Demo

A 60-second terminal demo of agentgw, recorded with
[VHS](https://github.com/charmbracelet/vhs). It runs a real agentgw build
against stand-in servers, so it needs no GPUs, models or API keys:

- `fake_upstreams.py`: an OpenAI-compatible model on port 18001 that
  reports large token usage, and an MCP server on port 18002 with three CRM
  tools. Creating the file `demo/poisoned` makes the server rewrite the
  `get_order` description, the way a compromised server would.
- `demo.yaml`: agentgw config with a $1.00 task budget, loop detection and
  tool pinning.
- `demo-lib.sh`: the commands used on screen (`loop_demo`, `budget_demo`,
  `list_tools`, `compromise_server`, `call_tool`, `review_tools`,
  `restore_server`, `ledger`).
- `demo.tape`: the VHS script.

## Record

```bash
brew install vhs        # also installs ffmpeg and ttyd
make demo-video         # writes demo/out/demo.mp4 and demo/out/demo.gif
```

## Run it by hand

```bash
make build
export DEMO_DIR=$PWD/demo AGENTGW_BIN=$PWD/bin/agentgw
source demo/demo-lib.sh
demo_up
loop_demo
budget_demo
demo_down
```

The published video is on the [agentgw website](https://devopsarchaeologist.github.io/agentgw/#demo).
