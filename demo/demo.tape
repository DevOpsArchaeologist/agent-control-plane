# Terminal part of the agentgw demo video. Run from the repository root
# with: make demo-video (records this, then demo/compose.sh adds the slides).
Output demo/out/terminal.mp4

Set Shell bash
Set FontSize 17
Set Width 1280
Set Height 720
Set Padding 26
Set Theme "TokyoNight"
Set TypingSpeed 24ms
Env BASH_SILENCE_DEPRECATION_WARNING "1"

Hide
Type "export PS1='$ ' DEMO_DIR=$PWD/demo AGENTGW_BIN=$PWD/bin/agentgw; source demo/demo-lib.sh; demo_up; clear"
Enter
Sleep 2s
Show

Type "# 1. One request from a user flows through five agents." Enter
Sleep 700ms
Type "flow_demo" Enter
Sleep 9s
Type "# One run ID ties it together: cost, tokens and the user, per agent." Enter
Sleep 700ms
Type "run_cost run_7f3a" Enter
Sleep 7s
Type "clear" Enter

Type "# 2. An agent gets stuck alternating between two tools." Enter
Sleep 700ms
Type "loop_demo" Enter
Sleep 4.5s
Type "clear" Enter

Type "# 3. Each call is expensive. This task may spend $1.00." Enter
Sleep 700ms
Type "budget_demo" Enter
Sleep 4s
Type "# Cost is known after the model answers, so the next call is refused." Enter
Sleep 2s
Type "clear" Enter

Type "# 4. MCP tool descriptions reach the model as instructions." Enter
Sleep 700ms
Type "list_tools run_a" Enter
Sleep 1.5s
Type "compromise_server" Enter
Sleep 2.5s
Type "list_tools run_b    # get_order is hidden from the agent" Enter
Sleep 2s
Type "call_tool run_b get_order" Enter
Sleep 2.5s
Type "review_tools        # what the operator sees" Enter
Sleep 2s
Type "restore_server" Enter
Sleep 1s
Type "call_tool run_c get_order" Enter
Sleep 2.5s

Hide
Type "demo_down" Enter
