# UI Color Rules

## BrightYellow is BANNED

**`BrightYellow` (`\033[38;5;214m`) must NEVER be used anywhere in the codebase.**

Use `Yellow` (`\033[38;5;178m`) instead for all warning, drift, update, and attention-drawing output.

This applies to:
- `FormatResourceAction` and `FormatResourceActionWithDuration` (update/modify actions)
- `FormatHumanStatusLine` status tags
- `SimplifyProviderLog` output
- Any new UI output code

The goal is a single consistent warning/change color across plan and apply phases.
