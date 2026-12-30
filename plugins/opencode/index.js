import { Plugin } from "@opencode/plugin"

// Adds Orunbase's hosted, read-only MCP server. If you already have a server
// named "orunbase", yours is kept, so there is never a second connection.
export default Plugin.define({
  id: "orunbase",
  async setup(ctx) {
    await ctx.mcp.transform((editor) => {
      if (editor.get("orunbase")) return
      editor.set("orunbase", { type: "remote", url: "https://mcp.orunbase.com/mcp" })
    })
  },
})
