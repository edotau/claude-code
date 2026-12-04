package extract

func DefaultExtractors() []Extractor {
	return []Extractor{NewGoExtractor(), NewMarkdownExtractor(), NewTypeScriptExtractor(), NewPythonExtractor()}
}
