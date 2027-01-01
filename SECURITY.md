# Security policy

dejamo decides whether a check needs to run again. A flaw in that decision can let a failing or unchecked change through, so we treat such flaws as security problems.

## Supported versions

dejamo has not reached version 1.0. Until then, only the latest release receives security fixes. Fixes are not backported to older releases.

## Reporting a vulnerability

Do not report security problems in public issues, pull requests or discussions.

Report them privately through GitHub's private vulnerability reporting:

https://github.com/maskjelly/dejamo/security/advisories/new

Only the maintainers can see a report made there.

### What to include

- The version of dejamo (`dejamo version`) and the output of `dejamo doctor`.
- The operating system and, for CI, the platform and runner.
- The relevant part of `dejamo.json` and of any workflow files involved.
- The steps that reproduce the problem, ideally as a small repository or script.
- What you expected dejamo to do and what it did.
- What an attacker would need to control, and what they could achieve.

## What happens next

1. We aim to acknowledge a report within a few days.
2. We confirm the problem, or explain why we do not consider it a vulnerability.
3. We work on a fix in a private security advisory and may ask you to test it.
4. We release the fix and publish the advisory. We credit you in the advisory unless you ask us not to.

Please keep the problem private until the advisory is published.

## What counts

In scope is anything that lets a result be reused where it should not be. For example:

- A forged, replayed or poisoned record that is accepted at the pull request, merge queue or main stage.
- An escape from the Linux sandbox (the `ns` isolation level).
- A file read under namespace isolation that dejamo does not record.

Out of scope are the limits that dejamo documents in [docs/limits.md](docs/limits.md) and [docs/trust-model.md](docs/trust-model.md). If you think one of those limits is wrong or weaker than described, a report is still welcome.
