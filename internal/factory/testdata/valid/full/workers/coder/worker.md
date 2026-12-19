---
workerRole: implement
model: m-coder
runner: big
secrets: []
requiredRepos: [{owner: acme, name: app}]
x-agentorbit:
  idleTimeoutMinutes: 30
  ceilingTimeout: 6h
---
You write code.
