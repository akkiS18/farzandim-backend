package services

import "testing"

func TestNormalizeUzbekName(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"Azizbek Karimov", "azizbek karimov"},
		{"Азизбек Каримов", "azizbek karimov"},
		{"O'tkir Ғафуров", "otkir gafurov"},
		{"Oʻtkir G‘afurov", "otkir gafurov"},
		{"  Шаҳзода   Қодирова! ", "shahzoda qodirova"},
	}
	for _, tc := range cases {
		if got := NormalizeUzbekName(tc.in); got != tc.want {
			t.Errorf("NormalizeUzbekName(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestComputeChildNameSimilarity(t *testing.T) {
	if sc := ComputeChildNameSimilarity("Azizbek Karimov", "Azizbek Karimov"); sc != 1.0 {
		t.Errorf("exact match = %v, want 1.0", sc)
	}
	if sc := ComputeChildNameSimilarity("Azizbek Karimov", "Karimov Azizbek"); sc != 1.0 {
		t.Errorf("reversed order = %v, want 1.0", sc)
	}
	if sc := ComputeChildNameSimilarity("Азизбек Каримов", "Azizbek Karimov"); sc != 1.0 {
		t.Errorf("cyrillic vs latin = %v, want 1.0", sc)
	}
	if sc := ComputeChildNameSimilarity("O'tkir Rahimov", "Oʻtkir Rahimov"); sc != 1.0 {
		t.Errorf("apostrophe variant = %v, want 1.0", sc)
	}
	if sc := ComputeChildNameSimilarity("Aziz Karimov", "Azizbek Karimov"); sc < 0.80 {
		t.Errorf("short-name match = %v, want >= 0.80", sc)
	}
	if sc := ComputeChildNameSimilarity("Madina Karimova", "Azizbek Karimov"); sc >= 0.65 {
		t.Errorf("siblings sharing last name should NOT match >= 0.65, got %v", sc)
	}
}

func TestSuggestChildMerges(t *testing.T) {
	schoolStudents := []SchoolStudentCandidate{
		{SchoolID: "s1", SchoolName: "1-maktab", SchoolStudentID: 10, FullName: "Каримов Азизбек", ClassName: "5-A"},
		{SchoolID: "s1", SchoolName: "1-maktab", SchoolStudentID: 11, FullName: "Karimova Madina", ClassName: "2-B"},
	}
	unlinked := []UnlinkedChildCandidate{
		{GlobalChildID: "g1", PublicGamesStudentID: 101, FullName: "Azizbek Karimov", GradeLevel: 5, XP: 450, Level: 3},
		{GlobalChildID: "g2", PublicGamesStudentID: 102, FullName: "Jasur Aliyev", GradeLevel: 3, XP: 100, Level: 1},
	}

	suggestions := SuggestChildMerges(schoolStudents, unlinked, 0.65)
	if len(suggestions) != 1 {
		t.Fatalf("expected 1 suggestion (Azizbek only), got %d: %+v", len(suggestions), suggestions)
	}
	if suggestions[0].GlobalChildID != "g1" || suggestions[0].SchoolStudentID != 10 {
		t.Errorf("unexpected suggestion match: %+v", suggestions[0])
	}
	if suggestions[0].Similarity != 1.0 {
		t.Errorf("expected similarity 1.0, got %v", suggestions[0].Similarity)
	}
}
