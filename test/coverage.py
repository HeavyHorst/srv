"""Summarize Go cross-package coverage and newly skipped tests for CI."""

import json
import sys
from collections import Counter
from pathlib import Path


def coverage(directory):
    # Each test binary contributes a copy of the blocks it instrumented.
    blocks = {}
    with (directory / 'coverage.out').open() as profile:
        if next(profile).strip() != 'mode: set':
            raise ValueError('expected -covermode=set')
        for line in profile:
            location, size, hit = line.split()
            key = (location, int(size))
            blocks[key] = blocks.get(key, False) or int(hit) > 0
    covered, total = Counter(), Counter()
    for (location, size), hit in blocks.items():
        package = location.rsplit('/', 1)[0].removeprefix('srv/')
        total[package] += size
        if hit:
            covered[package] += size
    if not total:
        raise ValueError('empty coverage profile')
    return {p: 100 * covered[p] / n for p, n in total.items() if n}


def skipped(directory):
    result = set()
    with (directory / 'tests.json').open() as events:
        for line in events:
            event = json.loads(line)
            if event['Action'] == 'skip' and 'Test' in event:
                result.add(f"{event['Package']}.{event['Test']}")
    return result


def main(head, base=None):
    current = coverage(head)
    previous = coverage(base) if base else {}
    print('### Cross-package statement coverage\n')
    print('| Package | Covered | Change vs PR base |\n|---|---:|---:|')
    for package, percent in sorted(current.items()):
        change = ''
        if package in previous:
            delta = percent - previous[package]
            change = f'{delta:+.2f} pp'
        print(f'| `{package}` | {percent:.2f}% | {change} |')

    tests = skipped(head)
    if base:
        new = tests - skipped(base)
        print(f'\n### Newly skipped tests ({len(new)})\n')
        for name in sorted(new):
            print(f'- `{name}`')
        tests -= new
    label = 'Also skipped on the base' if base else 'Skipped tests'
    print(f'\n<details><summary>{label} ({len(tests)})</summary>\n')
    for name in sorted(tests):
        print(f'- `{name}`')
    print('\n</details>')


if __name__ == '__main__':
    main(*map(Path, sys.argv[1:]))
