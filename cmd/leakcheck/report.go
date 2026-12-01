package main

import (
	"encoding/json"
	"encoding/xml"
	"fmt"
	"os"
	"strings"

	"github.com/jakereddin/leakcheck"
)

// ---- JUnit XML ----

type junitSuite struct {
	XMLName  xml.Name    `xml:"testsuite"`
	Name     string      `xml:"name,attr"`
	Tests    int         `xml:"tests,attr"`
	Failures int         `xml:"failures,attr"`
	Skipped  int         `xml:"skipped,attr"`
	Cases    []junitCase `xml:"testcase"`
}

type junitCase struct {
	Name    string        `xml:"name,attr"`
	Class   string        `xml:"classname,attr"`
	Failure *junitMessage `xml:"failure,omitempty"`
	Skipped *junitMessage `xml:"skipped,omitempty"`
	Out     string        `xml:"system-out,omitempty"`
}

type junitMessage struct {
	Message string `xml:"message,attr"`
	Text    string `xml:",chardata"`
}

// writeJUnit writes one test case. A leak is a failure; an inconclusive run is
// reported as skipped, because it is neither a pass nor a finding.
func writeJUnit(path string, r leakcheck.Result, program []string) error {
	summary := firstLine(r.String())
	tc := junitCase{Name: "timing side channel", Class: "leakcheck." + program[0], Out: r.String()}
	suite := junitSuite{Name: "leakcheck", Tests: 1}
	switch r.Verdict {
	case leakcheck.Leak:
		tc.Failure = &junitMessage{Message: summary, Text: r.String()}
		suite.Failures = 1
	case leakcheck.Inconclusive:
		tc.Skipped = &junitMessage{Message: summary}
		suite.Skipped = 1
	}
	suite.Cases = []junitCase{tc}
	b, err := xml.MarshalIndent(suite, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, append([]byte(xml.Header), append(b, '\n')...), 0o644)
}

// ---- SARIF 2.1.0 ----

type sarifLog struct {
	Schema  string     `json:"$schema"`
	Version string     `json:"version"`
	Runs    []sarifRun `json:"runs"`
}

type sarifRun struct {
	Tool    sarifTool     `json:"tool"`
	Results []sarifResult `json:"results"`
}

type sarifTool struct {
	Driver sarifDriver `json:"driver"`
}

type sarifDriver struct {
	Name           string      `json:"name"`
	InformationURI string      `json:"informationUri"`
	Rules          []sarifRule `json:"rules"`
}

type sarifRule struct {
	ID               string       `json:"id"`
	Name             string       `json:"name"`
	ShortDescription sarifText    `json:"shortDescription"`
	HelpURI          string       `json:"helpUri,omitempty"`
	DefaultConfig    *sarifConfig `json:"defaultConfiguration,omitempty"`
}

type sarifConfig struct {
	Level string `json:"level"`
}

type sarifText struct {
	Text string `json:"text"`
}

type sarifResult struct {
	RuleID    string          `json:"ruleId"`
	Level     string          `json:"level"`
	Message   sarifText       `json:"message"`
	Locations []sarifLocation `json:"locations,omitempty"`
}

type sarifLocation struct {
	Physical struct {
		Artifact struct {
			URI string `json:"uri"`
		} `json:"artifactLocation"`
		Region struct {
			StartLine int `json:"startLine"`
		} `json:"region"`
	} `json:"physicalLocation"`
}

// writeSARIF writes a SARIF log. A clean run has no results. source is a file
// to attach a result to (SARIF consumers such as GitHub code scanning need a
// path in the repository); when it is empty the result has no location.
func writeSARIF(path string, r leakcheck.Result, source string) error {
	run := sarifRun{
		Tool: sarifTool{Driver: sarifDriver{
			Name:           "leakcheck",
			InformationURI: "https://github.com/jakereddin/leakcheck",
			Rules: []sarifRule{
				{ID: "LC001", Name: "TimingLeak", ShortDescription: sarifText{"Execution time depends on the input"},
					DefaultConfig: &sarifConfig{Level: "error"}},
				{ID: "LC002", Name: "InconclusiveTimingTest", ShortDescription: sarifText{"Timing test could not reach a trustworthy result"},
					DefaultConfig: &sarifConfig{Level: "warning"}},
			},
		}},
		Results: []sarifResult{},
	}
	var res *sarifResult
	switch r.Verdict {
	case leakcheck.Leak:
		res = &sarifResult{RuleID: "LC001", Level: "error"}
	case leakcheck.Inconclusive:
		res = &sarifResult{RuleID: "LC002", Level: "warning"}
	}
	if res != nil {
		res.Message = sarifText{r.String()}
		if source != "" {
			var loc sarifLocation
			loc.Physical.Artifact.URI = strings.ReplaceAll(source, "\\", "/")
			loc.Physical.Region.StartLine = 1
			res.Locations = []sarifLocation{loc}
		}
		run.Results = append(run.Results, *res)
	}
	b, err := json.MarshalIndent(sarifLog{
		Schema:  "https://json.schemastore.org/sarif-2.1.0.json",
		Version: "2.1.0",
		Runs:    []sarifRun{run},
	}, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, append(b, '\n'), 0o644)
}

func firstLine(s string) string {
	line, _, _ := strings.Cut(s, "\n")
	return line
}

// writeReports writes the optional report files. A failure here is reported
// but does not change the verdict's exit status.
func writeReports(junit, sarif, source string, r leakcheck.Result, program []string) error {
	if junit != "" {
		if err := writeJUnit(junit, r, program); err != nil {
			return fmt.Errorf("writing -junit file: %w", err)
		}
	}
	if sarif != "" {
		if err := writeSARIF(sarif, r, source); err != nil {
			return fmt.Errorf("writing -sarif file: %w", err)
		}
	}
	return nil
}
