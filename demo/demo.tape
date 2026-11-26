# Record the agentgw demo video. Run from the repository root: make demo-video
Output demo/out/demo.mp4
Output demo/out/demo.gif

Set Shell bash
Set FontSize 18
Set Width 1280
Set Height 720
Set Padding 28
Set Theme "TokyoNight"
Set TypingSpeed 28ms
Env BASH_SILENCE_DEPRECATION_WARNING "1"

Hide
Type "export PS1='$ ' DEMO_DIR=$PWD/demo AGENTGW_BIN=$PWD/bin/agentgw; source demo/demo-lib.sh; demo_up; clear"
Enter
Sleep 2s
Show

Type "# agentgw: spending limits and circuit breakers for AI agents" Enter
Sleep 1.2s
Type "# Scene 1. A support agent gets stuck alternating between two tools." Enter
Sleep 800ms
Type "loop_demo" Enter
Sleep 4.5s
Type "# agentgw saw the cycle across the whole task and stopped it." Enter
Sleep 2s
Type "clear" Enter

Type "# Scene 2. Each model call is expensive. This task may spend $1.00." Enter
Sleep 800ms
Type "budget_demo" Enter
Sleep 4s
Type "# Cost is known after the model answers, so the next call is the one refused." Enter
Sleep 2.2s
Type "clear" Enter

Type "# Scene 3. MCP tool descriptions go straight to the model as instructions." Enter
Sleep 800ms
Type "list_tools run_a" Enter
Sleep 1.8s
Type "compromise_server" Enter
Sleep 2.5s
Type "list_tools run_b    # get_order is hidden from the agent" Enter
Sleep 2s
Type "call_tool run_b get_order" Enter
Sleep 2.5s
Type "review_tools        # what the operator sees" Enter
Sleep 2.2s
Type "restore_server" Enter
Sleep 1.2s
Type "call_tool run_c get_order" Enter
Sleep 2s
Type "clear" Enter

Type "# Every call is recorded: who, what, and the outcome." Enter
Sleep 600ms
Type "ledger run_loop" Enter
Sleep 3.5s
Type "# Early access: devopsarchaeologist.github.io/agentgw" Enter
Sleep 3s

Hide
Type "demo_down" Enter
