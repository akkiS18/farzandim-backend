package services

import (
	"math"
	"sort"
	"strings"
	"unicode"
)

// SchoolStudentCandidate represents a student record from a school tenant DB.
type SchoolStudentCandidate struct {
	SchoolID        string `json:"school_id"`
	SchoolName      string `json:"school_name"`
	SchoolStudentID int    `json:"school_student_id"`
	FirstName       string `json:"first_name"`
	LastName        string `json:"last_name"`
	FullName        string `json:"full_name"`
	ClassName       string `json:"class_name"`
}

// UnlinkedChildCandidate represents a games-only child profile not yet linked to a school.
type UnlinkedChildCandidate struct {
	GlobalChildID        string `json:"global_child_id"`
	PublicGamesStudentID int64  `json:"public_games_student_id"`
	FirstName            string `json:"first_name"`
	LastName             string `json:"last_name"`
	FullName             string `json:"full_name"`
	GradeLevel           int    `json:"grade_level"`
	XP                   int    `json:"xp"`
	Level                int    `json:"level"`
}

// MergeSuggestion proposes merging a games-only child with a matching school student (explicit user opt-in only).
type MergeSuggestion struct {
	GlobalChildID        string  `json:"global_child_id"`
	PublicGamesStudentID int64   `json:"public_games_student_id"`
	ChildFullName        string  `json:"child_full_name"`
	ChildGradeLevel      int     `json:"child_grade_level"`
	ChildXP              int     `json:"child_xp"`
	ChildLevel           int     `json:"child_level"`
	SchoolID             string  `json:"school_id"`
	SchoolName           string  `json:"school_name"`
	SchoolStudentID      int     `json:"school_student_id"`
	SchoolStudentName    string  `json:"school_student_name"`
	SchoolClassName      string  `json:"school_class_name"`
	Similarity           float64 `json:"similarity"`
}

var cyrillicToLatinMap = map[rune]string{
	'а': "a", 'б': "b", 'в': "v", 'г': "g", 'ғ': "g", 'д': "d",
	'е': "e", 'ё': "yo", 'ж': "j", 'з': "z", 'и': "i", 'й': "y",
	'к': "k", 'қ': "q", 'л': "l", 'м': "m", 'н': "n", 'о': "o",
	'п': "p", 'р': "r", 'с': "s", 'т': "t", 'у': "u", 'ў': "o",
	'ф': "f", 'х': "x", 'ҳ': "h", 'ц': "ts", 'ч': "ch", 'ш': "sh",
	'щ': "sh", 'ъ': "", 'ы': "i", 'ь': "", 'э': "e", 'ю': "yu", 'я': "ya",
}

// NormalizeUzbekName lowercases, transliterates Cyrillic Uzbek/Russian to Latin, strips apostrophes/punctuation,
// and collapses whitespace.
func NormalizeUzbekName(raw string) string {
	s := strings.ToLower(strings.TrimSpace(raw))
	var b strings.Builder
	b.Grow(len(s))
	lastSpace := true
	for _, r := range s {
		// Ignore Uzbek apostrophe/modifier variants so o' / o‘ / oʻ / o all match identically
		switch r {
		case '\'', '‘', '’', 'ʻ', 'ʼ', '`', '´', '"', '«', '»':
			continue
		}
		if mapped, ok := cyrillicToLatinMap[r]; ok {
			b.WriteString(mapped)
			lastSpace = false
			continue
		}
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			b.WriteRune(r)
			lastSpace = false
			continue
		}
		if !lastSpace {
			b.WriteByte(' ')
			lastSpace = true
		}
	}
	return strings.TrimSpace(b.String())
}

func levenshteinDistance(a, b string) int {
	ra := []rune(a)
	rb := []rune(b)
	la, lb := len(ra), len(rb)
	if la == 0 {
		return lb
	}
	if lb == 0 {
		return la
	}
	prev := make([]int, lb+1)
	curr := make([]int, lb+1)
	for j := 0; j <= lb; j++ {
		prev[j] = j
	}
	for i := 1; i <= la; i++ {
		curr[0] = i
		for j := 1; j <= lb; j++ {
			cost := 1
			if ra[i-1] == rb[j-1] {
				cost = 0
			}
			del := prev[j] + 1
			ins := curr[j-1] + 1
			sub := prev[j-1] + cost
			m := del
			if ins < m {
				m = ins
			}
			if sub < m {
				m = sub
			}
			curr[j] = m
		}
		prev, curr = curr, prev
	}
	return prev[lb]
}

func tokenSimilarity(a, b string) float64 {
	if a == b {
		return 1.0
	}
	if a == "" || b == "" {
		return 0.0
	}
	ra, rb := []rune(a), []rune(b)
	minLen, maxLen := len(ra), len(rb)
	shorter, longer := a, b
	if minLen > maxLen {
		minLen, maxLen = maxLen, minLen
		shorter, longer = b, a
	}
	dist := levenshteinDistance(a, b)
	lev := 1.0 - float64(dist)/float64(maxLen)

	// Boost clear nickname/prefix matches such as "aziz" <-> "azizbek" (min 3 runes)
	if minLen >= 3 && strings.HasPrefix(longer, shorter) {
		prefixScore := 0.85
		if lev > prefixScore {
			return lev
		}
		return prefixScore
	}
	return lev
}

// ComputeChildNameSimilarity returns a 0..1 similarity score that is invariant to token order,
// Uzbek apostrophe variants, and Cyrillic/Latin transliteration.
func ComputeChildNameSimilarity(nameA, nameB string) float64 {
	normA := NormalizeUzbekName(nameA)
	normB := NormalizeUzbekName(nameB)
	if normA == "" || normB == "" {
		return 0.0
	}
	if normA == normB {
		return 1.0
	}

	toksA := strings.Fields(normA)
	toksB := strings.Fields(normB)
	if len(toksA) == 0 || len(toksB) == 0 {
		return 0.0
	}

	// Ensure shorter list is matched into longer list (greedy optimal pair matching)
	left, right := toksA, toksB
	if len(left) > len(right) {
		left, right = right, left
	}

	used := make([]bool, len(right))
	sum := 0.0
	for _, lt := range left {
		bestIdx := -1
		bestScore := -1.0
		for j, rt := range right {
			if used[j] {
				continue
			}
			sc := tokenSimilarity(lt, rt)
			if sc > bestScore {
				bestScore = sc
				bestIdx = j
			}
		}
		if bestIdx >= 0 {
			used[bestIdx] = true
			sum += bestScore
		}
	}

	avg := sum / float64(len(left))
	// Slight penalty if token counts differ significantly (e.g. extra unmatched middle/last name)
	if len(right) > len(left) {
		ratio := float64(len(left)) / float64(len(right))
		avg = avg * (0.85 + 0.15*ratio)
	}
	// If both have >= 2 tokens and one pair is clearly a different first name (e.g. sibling sharing last name),
	// keep the score below the merge threshold so siblings aren't falsely suggested.
	if len(left) >= 2 && len(right) >= 2 {
		// Recompute minimum pair score among matched tokens
		used2 := make([]bool, len(right))
		minPair := 1.0
		for _, lt := range left {
			bestIdx := -1
			bestScore := -1.0
			for j, rt := range right {
				if used2[j] {
					continue
				}
				sc := tokenSimilarity(lt, rt)
				if sc > bestScore {
					bestScore = sc
					bestIdx = j
				}
			}
			if bestIdx >= 0 {
				used2[bestIdx] = true
				if bestScore < minPair {
					minPair = bestScore
				}
			}
		}
		if minPair < 0.55 {
			avg = math.Min(avg, 0.50)
		}
	}

	if avg < 0 {
		return 0
	}
	if avg > 1 {
		return 1
	}
	return math.Round(avg*1000) / 1000
}

// SuggestChildMerges pairs each school student with its best matching unlinked games-only child above threshold.
func SuggestChildMerges(
	schoolStudents []SchoolStudentCandidate,
	unlinkedChildren []UnlinkedChildCandidate,
	threshold float64,
) []MergeSuggestion {
	if threshold <= 0 {
		threshold = 0.65
	}
	suggestions := []MergeSuggestion{}
	for _, st := range schoolStudents {
		stName := strings.TrimSpace(st.FullName)
		if stName == "" {
			stName = strings.TrimSpace(st.FirstName + " " + st.LastName)
		}
		bestScore := 0.0
		var bestChild *UnlinkedChildCandidate
		for i := range unlinkedChildren {
			ch := &unlinkedChildren[i]
			chName := strings.TrimSpace(ch.FullName)
			if chName == "" {
				chName = strings.TrimSpace(ch.FirstName + " " + ch.LastName)
			}
			sc := ComputeChildNameSimilarity(stName, chName)
			if sc >= threshold && sc > bestScore {
				bestScore = sc
				bestChild = ch
			}
		}
		if bestChild != nil {
			chName := strings.TrimSpace(bestChild.FullName)
			if chName == "" {
				chName = strings.TrimSpace(bestChild.FirstName + " " + bestChild.LastName)
			}
			suggestions = append(suggestions, MergeSuggestion{
				GlobalChildID:        bestChild.GlobalChildID,
				PublicGamesStudentID: bestChild.PublicGamesStudentID,
				ChildFullName:        chName,
				ChildGradeLevel:      bestChild.GradeLevel,
				ChildXP:              bestChild.XP,
				ChildLevel:           bestChild.Level,
				SchoolID:             st.SchoolID,
				SchoolName:           st.SchoolName,
				SchoolStudentID:      st.SchoolStudentID,
				SchoolStudentName:    stName,
				SchoolClassName:      st.ClassName,
				Similarity:           bestScore,
			})
		}
	}

	sort.Slice(suggestions, func(i, j int) bool {
		return suggestions[i].Similarity > suggestions[j].Similarity
	})
	return suggestions
}
