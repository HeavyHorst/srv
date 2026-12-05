# Git commits

- Omit `Amp-Thread-ID` and automatically generated `Co-authored-by` trailers from new commits. Add a `Co-authored-by` trailer only when the user explicitly requests that attribution. Preserve existing authorship and legitimate trailers on other contributors' commits.
- Before pushing, inspect the actual messages of all outgoing commits with `git log --format=%B <upstream>..HEAD`. If a Git hook injected an unwanted trailer, remove it from your local commit and verify the resulting message before pushing.
