// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2021-present Guance, Inc.

package contract

import (
	"fmt"
	"strings"

	"github.com/GuanceCloud/platypus/pkg/engine/runtimev2"
)

const (
	// HeaderStartMarker opens a declarative YAML contract comment block at the top of a Platypus script.
	HeaderStartMarker = "@arbiter-contract"
	// HeaderEndMarker closes a declarative YAML contract comment block.
	HeaderEndMarker = "@end-arbiter-contract"
	// MaxHeaderContractBytes caps the raw YAML payload extracted from a script header.
	MaxHeaderContractBytes = 256 * 1024
)

// ExtractHeaderContract extracts, strictly parses, and validates an embedded
// `# @arbiter-contract` ... `# @end-arbiter-contract` YAML header at the top of script.
//
// Return semantics:
//   - (nil, false, nil): no header is present in script.
//   - (contract, true, nil): a valid header contract was extracted and passed ValidateContract.
//   - (nil, false, err): fail-closed error on unclosed header, stray end marker,
//     misplaced header after executable code, duplicate headers, non-comment lines
//     inside the header, oversized header, invalid/unknown-field YAML, or contract
//     validation failure.
func ExtractHeaderContract(script string) (*Contract, bool, error) {
	// Strip optional UTF-8 BOM at the beginning of the script.
	s := strings.TrimPrefix(script, "\xef\xbb\xbf")
	lines := strings.Split(s, "\n")

	var (
		seenCode        bool
		inHeader        bool
		headerFound     bool
		headerStartLine int
		yamlLines       []string
		yamlBytes       int
	)

	for i, rawLine := range lines {
		lineNo := i + 1
		line := strings.TrimSuffix(rawLine, "\r")
		isComment, afterHash, marker, extra := classifyHeaderCommentLine(line)

		if inHeader {
			if !isComment {
				if strings.TrimSpace(line) == "" {
					yamlLines = append(yamlLines, "")
					continue
				}
				return nil, false, fmt.Errorf(
					"arbiter contract header opened at line %d is unclosed (unexpected non-comment line at line %d)",
					headerStartLine, lineNo,
				)
			}
			if marker == HeaderStartMarker {
				return nil, false, fmt.Errorf(
					"duplicate %s header at line %d (previous header opened at line %d)",
					HeaderStartMarker, lineNo, headerStartLine,
				)
			}
			if marker == HeaderEndMarker {
				if extra != "" {
					return nil, false, fmt.Errorf(
						"unexpected trailing content %q on %s at line %d",
						extra, HeaderEndMarker, lineNo,
					)
				}
				inHeader = false
				headerFound = true
				continue
			}

			// Strip leading "# " (at most one space after "#") while preserving YAML indentation.
			yamlLine := strings.TrimPrefix(afterHash, " ")
			yamlBytes += len(yamlLine) + 1
			if yamlBytes > MaxHeaderContractBytes {
				return nil, false, fmt.Errorf(
					"arbiter contract header exceeds maximum size of %d bytes",
					MaxHeaderContractBytes,
				)
			}
			yamlLines = append(yamlLines, yamlLine)
			continue
		}

		// Outside header block.
		if !isComment {
			if strings.TrimSpace(line) != "" {
				seenCode = true
			}
			continue
		}

		switch marker {
		case HeaderStartMarker:
			if extra != "" {
				return nil, false, fmt.Errorf(
					"unexpected trailing content %q on %s at line %d",
					extra, HeaderStartMarker, lineNo,
				)
			}
			if headerFound {
				return nil, false, fmt.Errorf(
					"duplicate %s header at line %d",
					HeaderStartMarker, lineNo,
				)
			}
			if seenCode {
				return nil, false, fmt.Errorf(
					"%s header at line %d must appear at the top of the script before executable code",
					HeaderStartMarker, lineNo,
				)
			}
			inHeader = true
			headerStartLine = lineNo

		case HeaderEndMarker:
			return nil, false, fmt.Errorf(
				"unexpected %s at line %d without matching %s",
				HeaderEndMarker, lineNo, HeaderStartMarker,
			)
		}
	}

	if inHeader {
		return nil, false, fmt.Errorf(
			"unclosed %s header opened at line %d: missing # %s",
			HeaderStartMarker, headerStartLine, HeaderEndMarker,
		)
	}
	if !headerFound {
		return nil, false, nil
	}

	yamlBody := strings.Join(yamlLines, "\n")
	if strings.TrimSpace(yamlBody) == "" {
		return nil, false, fmt.Errorf("empty %s header at line %d", HeaderStartMarker, headerStartLine)
	}

	c, err := ParseYAML([]byte(yamlBody))
	if err != nil {
		return nil, false, fmt.Errorf("invalid %s header YAML: %w", HeaderStartMarker, err)
	}

	report := ValidateContract(c)
	if !report.Valid {
		if len(report.Issues) > 0 {
			return nil, false, fmt.Errorf(
				"invalid %s header contract (%s): %s",
				HeaderStartMarker, report.Issues[0].Code, report.Issues[0].Message,
			)
		}
		return nil, false, fmt.Errorf("invalid %s header contract", HeaderStartMarker)
	}

	return c, true, nil
}

// CheckScriptWithHeader extracts any embedded `# @arbiter-contract` header from
// script and runs CheckScript against it using allowedFuncs.
// If no header is present, it returns (nil, nil, nil).
func CheckScriptWithHeader(script string, allowedFuncs map[string]*runtimev2.Fn) (*Contract, *CheckReport, error) {
	c, found, err := ExtractHeaderContract(script)
	if err != nil {
		return nil, nil, err
	}
	if !found {
		return nil, nil, nil
	}
	return c, CheckScript(c, script, allowedFuncs), nil
}

func classifyHeaderCommentLine(line string) (isComment bool, afterHash, marker, extra string) {
	trimmedLeft := strings.TrimLeft(line, " \t")
	if !strings.HasPrefix(trimmedLeft, "#") {
		return false, "", "", ""
	}
	afterHash = trimmedLeft[1:]
	body := strings.TrimSpace(afterHash)
	if body == "" {
		return true, afterHash, "", ""
	}
	fields := strings.Fields(body)
	if len(fields) == 0 {
		return true, afterHash, "", ""
	}
	switch fields[0] {
	case HeaderStartMarker:
		return true, afterHash, HeaderStartMarker, strings.TrimSpace(strings.TrimPrefix(body, HeaderStartMarker))
	case HeaderEndMarker:
		return true, afterHash, HeaderEndMarker, strings.TrimSpace(strings.TrimPrefix(body, HeaderEndMarker))
	default:
		return true, afterHash, "", ""
	}
}
