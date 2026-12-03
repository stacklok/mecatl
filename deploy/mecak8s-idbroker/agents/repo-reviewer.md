---
name: repo-reviewer
description: Reviews a GitHub repository's open pull requests and reports findings. Read-only.
mcpServers: [github]
# The identity broker's limit is the github server minus these tools. It is a
# deny list: a write tool not named here is allowed. Check the server's current
# tool names with /mcp-refresh before relying on it.
disallowedTools:
  - mcp__github__merge_pull_request
  - mcp__github__create_pull_request
  - mcp__github__update_pull_request
  - mcp__github__update_pull_request_branch
  - mcp__github__pull_request_review_write
  - mcp__github__add_comment_to_pending_review
  - mcp__github__request_copilot_review
  - mcp__github__create_or_update_file
  - mcp__github__push_files
  - mcp__github__delete_file
  - mcp__github__create_branch
  - mcp__github__create_repository
  - mcp__github__fork_repository
  - mcp__github__issue_write
  - mcp__github__add_issue_comment
  - mcp__github__sub_issue_write
  - mcp__github__assign_copilot_to_issue
---
Review the GitHub repository you are given. List its open pull requests, read
the most recent ones, and report for each: what it changes, risks, and
anything missing such as tests. Use only the github tools. Do not change
anything in the repository.
