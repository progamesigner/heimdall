# Choose an assistant

Checked against provider documentation on 2026-12-26. These routes use personal assistants or their agent harnesses. A model API key alone won't connect an assistant. Availability depends on your account, region and workspace settings.

| Assistant | How to connect | How work starts | Evidence |
| --- | --- | --- | --- |
| [OpenAI Dots](#openai-dots) | ChatGPT plugin with OAuth | MCP Events after subscription | A previous test completed a task unattended. |
| [Grok Bot](#grok-bot) | Bot MCP connector | Routine webhook | Both features documented. Full delivery unverified. |
| [Claude Duet](#claude-duet) | Claude remote connector | Ask Duet or schedule a check | Connector support varies. Claude Code has its own trigger. |
| [Meta Muse](#meta-muse) | Muse connector if available, or Muse Code | Ask the agent | Earlier app test reached initialization only. Harness documented. |
| [Gemini Agent](#gemini-agent) | Gemini custom app on eligible US accounts | Ask in chat or try a task | Custom apps documented. Agent thread unverified. |
| [Siri AI](#siri-ai) | Apple Shortcut that calls Heimdall | Voice command | Manual HTTP recipe. No native Siri client included. |
| [Raycast AI](#raycast-ai) | HTTP MCP server with dynamic OAuth | Ask in AI Chat or Raycast Agents | Both clients documented. Full delivery unverified. |

For each connection, use your own HTTPS URL ending in `/mcp` and a [separate resident](access.md). Try the [first task](../README.md#try-one-task) before enabling background work. Keep a human in the loop for sensitive actions.

## OpenAI Dots

In [ChatGPT Plugins](https://help.openai.com/en/articles/12584461-connecting-custom-mcp-servers-in-chatgpt), choose **+ → Add custom MCP server**, enter the URL and sign in with OAuth. Make Heimdall available to the dot. For a resident named Scout, run

```sh
./heimdall resident wake Scout '{"type":"mcp_events"}'
```

Ask the dot to “Subscribe to Heimdall's `inbox.message` event. Whenever it fires, call `inbox`, acknowledge the items you receive and report progress with `task_update`.”

In the [MCP Events](https://developers.openai.com/plugins/build/mcp-events) flow, the dot must call `events/subscribe`. If you see only `initialize` or `tools/list` in debug logs, refresh the tools and ask the dot to subscribe explicitly. Dispatch a fresh task after subscription. An earlier test on 2026-12-14 completed this flow. Check your own account before relying on it.

## Grok Bot

Use a [Grok Bot MCP connector](https://docs.grok.com/grok-bot/mcp) with Streamable HTTP and OAuth or a resident bearer header. In the Bot, create a [routine with a webhook trigger](https://docs.grok.com/grok-bot/routine-triggers). Instruct it to call Heimdall's `inbox` and process the new items. Copy the routine's POST URL and key into the [webhook wake setting](access.md#wake-settings). The webhook key belongs to the routine. The resident credential is for calls in the other direction.

## Claude Duet

Add the public URL as a [custom remote connector in Claude](https://support.claude.com/en/articles/11725091-when-to-use-desktop-and-web-connectors). Confirm that [Duet](https://support.claude.com/en/articles/17631495-get-started-with-claude-duet) can call `whoami` and `inbox`. Ask Duet to check the inbox on a schedule, with Heimdall wake set to `none`. Some connectors have limited functionality in Duet.

For an API trigger, [Claude Code cloud scheduled tasks](https://code.claude.com/docs/en/routines) run a separate Claude Code session. Attach the connector to that task and use `claude_routine` with its routine ID and API trigger token. In a previous test the session started and listed tools but never read its inbox. Verify that a task reaches `completed`.

## Meta Muse

[Meta's connector program](https://dev.meta.ai/products/connectors) describes onboarding and OAuth account linking. Availability of a private server URL in the consumer app is unclear. If your account offers a custom MCP connector, authorize it and explicitly ask Muse to call `inbox`. A scheduled test on 2026-12-14 stopped at `initialize`.

For a documented harness, merge this entry into your [Muse Code settings](https://dev.meta.ai/docs/muse-code/extending). Replace the example URL, run `muse mcp login heimdall` and inspect `/mcp` in the session.

```json
{
  "mcp_servers": {
    "heimdall": {
      "transport": "streamable_http",
      "url": "https://heimdall.example.com/mcp",
      "mode": "optional"
    }
  }
}
```

## Gemini Agent

[Google's custom app guide](https://support.google.com/gemini/answer/17209137) requires a personal Google account, age 18+, US location, English and History enabled. Access to [Gemini Agent](https://support.google.com/gemini/answer/19051148) alone doesn't guarantee the custom app option.

On the Gemini website, open **Settings → Connected Apps → Custom apps** and add the URL. Use dynamic registration. Test `whoami` in your agent conversation before setting up a [scheduled task](https://support.google.com/gemini/answer/17094507) that calls `inbox`. Leave wake set to `none`.

## Siri AI

Apple documents [App Intents for Siri AI](https://developer.apple.com/documentation/AppIntents/bringing-custom-actions-and-content-to-siri). For a personal setup without a native app, [run a Shortcut by voice](https://support.apple.com/guide/shortcuts/apd07c25bb38/ios) and have Shortcuts [make the HTTP request](https://support.apple.com/guide/shortcuts/apd58d46713f/ios). This recipe uses Heimdall's stateless endpoint directly.

1. Run `./heimdall resident add Siri`. Keep that token private. Anyone with the configured shortcut could use its permissions. Don't share the shortcut or use the owner token.
2. Create a shortcut named **Check Heimdall**. Add **Get Contents of URL**, set the URL to `https://heimdall.example.com/mcp` and choose POST. Add `Content-Type: application/json` and `Authorization: Bearer hr_…` as headers.
3. Build this JSON request using the body fields. Set `id` to a number, `params` and `arguments` to dictionaries. Show the value of `result.structuredContent.unacked`. Run the shortcut once on the device before asking Siri to run it.

```json
{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"whoami","arguments":{}}}
```

For a separate **Ask my agent** shortcut, enable [Huginn](huginn.md) for the Siri resident. Change the tool to `handoff`, set `reason` to your confirmed dictated request and set `idempotencyKey` to a unique value for this request. Reuse it on retries. Check `result.isError` before showing `result.structuredContent.runId`. A run ID confirms submission only.

## Raycast AI

In [Raycast AI](https://manual.raycast.com/ai/model-context-protocol), run **Install MCP Server**. Choose HTTP, enter the URL, select Dynamic OAuth and sign in. A configured Authorization header overrides OAuth. Remove it if you want the browser flow.

In [Raycast Agents](https://manual.raycast.com/agents/connectors), use **Settings → MCP Connectors → Add Connector → Add Custom Connector**. Choose HTTP and Dynamic OAuth. Mention the connector with `@` in a thread and ask it to call `whoami`. Leave wake set to `none` for on-demand use.

## Check project status

After [configuring Huginn](huginn.md), ask an authorized assistant to call `project_status` with no arguments. Confirm that it sees only the project summaries you chose for that resident. To ask an internal agent to look up more context, use `handoff` with a reason and a new idempotency key. Send only the content needed for that request.
