package lexicon

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"path"
	"sort"
	"strings"

	indigoLexicon "github.com/bluesky-social/indigo/atproto/lexicon"
)

// ValidateCrossReferences reports every ref in schemas that catalog cannot resolve.
// It collects every "ref" string and every string in a "refs" array at any depth
// of every .json file, expanding local "#frag" refs with the file's schema id.
func ValidateCrossReferences(schemas fs.FS, catalog indigoLexicon.Catalog) error {
	// ref -> schema ids it appears in
	refs := map[string]map[string]struct{}{}

	err := fs.WalkDir(schemas, ".", func(filePath string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() || path.Ext(filePath) != ".json" {
			return nil
		}
		data, err := fs.ReadFile(schemas, filePath)
		if err != nil {
			return fmt.Errorf("read %s: %w", filePath, err)
		}
		var doc any
		if err := json.Unmarshal(data, &doc); err != nil {
			return fmt.Errorf("parse %s: %w", filePath, err)
		}
		schemaID := ""
		if object, ok := doc.(map[string]any); ok {
			schemaID, _ = object["id"].(string)
		}
		collectRefs(doc, func(ref string) {
			if strings.HasPrefix(ref, "#") {
				ref = schemaID + ref
			}
			if refs[ref] == nil {
				refs[ref] = map[string]struct{}{}
			}
			refs[ref][schemaID] = struct{}{}
		})
		return nil
	})
	if err != nil {
		return fmt.Errorf("walk lexicon schemas: %w", err)
	}

	var dangling []string
	for ref, schemaIDs := range refs {
		if _, err := catalog.Resolve(ref); err == nil {
			continue
		}
		ids := make([]string, 0, len(schemaIDs))
		for id := range schemaIDs {
			ids = append(ids, id)
		}
		sort.Strings(ids)
		dangling = append(dangling, fmt.Sprintf("%s (in %s)", ref, strings.Join(ids, ", ")))
	}
	if len(dangling) == 0 {
		return nil
	}
	sort.Strings(dangling)
	return errors.New("unresolved lexicon references:\n  " + strings.Join(dangling, "\n  "))
}

// collectRefs calls visit for every "ref" string and every string in a "refs"
// array found anywhere in value.
func collectRefs(value any, visit func(string)) {
	switch typed := value.(type) {
	case map[string]any:
		for key, child := range typed {
			switch key {
			case "ref":
				if ref, ok := child.(string); ok {
					visit(ref)
					continue
				}
			case "refs":
				if list, ok := child.([]any); ok {
					for _, item := range list {
						if ref, ok := item.(string); ok {
							visit(ref)
						}
					}
					continue
				}
			}
			collectRefs(child, visit)
		}
	case []any:
		for _, child := range typed {
			collectRefs(child, visit)
		}
	}
}
