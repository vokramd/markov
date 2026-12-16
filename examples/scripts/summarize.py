import json
import sys

report = json.load(sys.stdin)
print(sys.argv[1], report["summary"])
