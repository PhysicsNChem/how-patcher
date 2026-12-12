#!/usr/bin/env python3.14
"""Reproducible repository LOC accounting using git ls-files (no basename exclusions).

Reports separate totals for Go production, Go tests, Go generated code, Python,
native C/C++/ObjC/Swift/Metal, JSON, and other tracked files, plus a per-layer
Go breakdown that explicitly includes producers/runtime.
"""
import argparse
import json
import pathlib
import subprocess
import sys

NATIVE_EXTS = {'.c', '.h', '.m', '.mm', '.cc', '.cpp', '.S', '.s', '.swift', '.metal'}


def is_generated_go(rel: str, raw: bytes) -> bool:
    if rel.endswith('_gen.go'):
        return True
    head = raw[:512].decode('utf-8', 'replace')
    return '// Code generated ' in head and 'DO NOT EDIT.' in head


def classify(rel: str, raw: bytes) -> str:
    ext = pathlib.Path(rel).suffix
    if ext == '.go':
        if is_generated_go(rel, raw):
            return 'go_generated'
        if rel.endswith('_test.go'):
            return 'go_test'
        return 'go_prod'
    if ext == '.py':
        return 'python'
    if ext in NATIVE_EXTS:
        return 'native'
    if ext == '.json':
        return 'json'
    return 'other'


def measure(repo: pathlib.Path) -> dict:
    out = subprocess.check_output(['git', '-C', str(repo), 'ls-files', '-z']).decode('utf-8')
    files = [f for f in out.split('\0') if f]

    cats = {k: {'files': 0, 'lines': 0} for k in
            ('go_prod', 'go_test', 'go_generated', 'python', 'native', 'json', 'other')}
    go_layers = {}
    producers_runtime = {'prod_files': 0, 'prod_lines': 0, 'test_files': 0, 'test_lines': 0}

    for rel in files:
        p = repo / rel
        if p.is_symlink() or not p.is_file():
            continue
        raw = p.read_bytes()
        lines = len(raw.splitlines())
        cat = classify(rel, raw)
        cats[cat]['files'] += 1
        cats[cat]['lines'] += lines

        if cat in ('go_prod', 'go_test', 'go_generated'):
            layer = rel.split('/', 1)[0]
            slot = go_layers.setdefault(layer, {'prod': 0, 'test': 0, 'generated': 0})
            if cat == 'go_prod':
                slot['prod'] += lines
            elif cat == 'go_test':
                slot['test'] += lines
            else:
                slot['generated'] += lines

            if rel.startswith('producers/runtime/'):
                if cat == 'go_prod':
                    producers_runtime['prod_files'] += 1
                    producers_runtime['prod_lines'] += lines
                elif cat == 'go_test':
                    producers_runtime['test_files'] += 1
                    producers_runtime['test_lines'] += lines

    return {
        'categories': cats,
        'go_by_layer': dict(sorted(go_layers.items())),
        'producers_runtime': producers_runtime,
    }


def main(argv=None) -> int:
    ap = argparse.ArgumentParser(description=__doc__.splitlines()[0])
    ap.add_argument('--repo', default='.', help='git repository root')
    ap.add_argument('--json', action='store_true', help='emit JSON')
    a = ap.parse_args(argv)
    data = measure(pathlib.Path(a.repo).resolve())
    if a.json:
        print(json.dumps(data, indent=2))
        return 0
    print('Category         Files     Lines')
    print('--------------------------------')
    for k, v in data['categories'].items():
        print(f'{k:15s} {v["files"]:6d} {v["lines"]:9d}')
    print('\nGo LOC by layer (prod / test / generated):')
    for layer, v in data['go_by_layer'].items():
        print(f'  {layer:12s} {v["prod"]:7d} / {v["test"]:7d} / {v["generated"]:5d}')
    pr = data['producers_runtime']
    print(f'\nproducers/runtime (included in producers above): '
          f'{pr["prod_lines"]} prod ({pr["prod_files"]} files), '
          f'{pr["test_lines"]} test ({pr["test_files"]} files)')
    return 0


if __name__ == '__main__':
    sys.exit(main())
