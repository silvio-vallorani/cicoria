#!/usr/bin/env python3
# PostToolUse hook: after Claude edits a Go file, add the Apache license
# header when it lacks one (as "make license" would) and run gofmt on it.
import datetime, json, shutil, subprocess, sys

path = json.load(sys.stdin).get("tool_input", {}).get("file_path", "")
if not path.endswith(".go"):
    sys.exit(0)

try:
    with open(path) as f:
        src = f.read()
except OSError:
    sys.exit(0)

if "Licensed under the Apache License" not in src[:1000]:
    header = f"""// Copyright {datetime.date.today().year} Simone Vellei
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

"""
    with open(path, "w") as f:
        f.write(header + src)

if shutil.which("gofmt"):
    r = subprocess.run(["gofmt", "-w", path], capture_output=True, text=True)
    if r.returncode != 0:
        # Exit 2 shows the error to Claude, so it fixes the syntax.
        print(r.stderr, file=sys.stderr)
        sys.exit(2)
