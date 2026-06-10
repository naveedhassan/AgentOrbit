#!/bin/bash
# Data Formatter — a reusable skill/tool for formatting data
# Usage: ./format.sh <input-file> <output-file> [format-type]
#
# Format types:
#   table    - convert key=value lines to a markdown table
#   json     - pretty-print JSON data
#   summary  - compute basic stats (line count, word count)

INPUT="$1"
OUTPUT="$2"
TYPE="${3:-table}"

if [ ! -f "$INPUT" ]; then
  echo "Error: input file $INPUT not found"
  exit 1
fi

mkdir -p "$(dirname "$OUTPUT")"

case "$TYPE" in
  table)
    echo "# Data Table" > "$OUTPUT"
    echo "" >> "$OUTPUT"
    echo "| Key | Value |" >> "$OUTPUT"
    echo "|-----|-------|" >> "$OUTPUT"
    while IFS='=' read -r key value; do
      echo "| $key | $value |" >> "$OUTPUT"
    done < "$INPUT"
    echo "" >> "$OUTPUT"
    echo "Rows: $(wc -l < "$INPUT")" >> "$OUTPUT"
    ;;
  json)
    if command -v jq &>/dev/null; then
      jq . "$INPUT" > "$OUTPUT" 2>&1
    else
      python3 -m json.tool "$INPUT" > "$OUTPUT" 2>&1
    fi
    ;;
  summary)
    {
      echo "# Data Summary"
      echo ""
      echo "- **Lines**: $(wc -l < "$INPUT")"
      echo "- **Words**: $(wc -w < "$INPUT")"
      echo "- **Characters**: $(wc -c < "$INPUT")"
      echo "- **File**: $INPUT"
    } > "$OUTPUT"
    ;;
esac

echo "Written to $OUTPUT"
