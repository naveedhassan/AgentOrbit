---
worker: coder
requiredRepos: [{owner: acme, name: app}]
triggers:
  - provider: schedule
    event: cron_fired
    schedule: {cron: "0 3 * * *"}
---
Run the nightly job.
