package handlers

import (
	"testing"
)

func TestBuildSocialPassportWorkbook(t *testing.T) {
	classes := []socialPassportClassData{
		{
			ID:   1,
			Name: "4-A",
			Students: []*socialPassportStudent{
				{
					ID:             101,
					LastName:       "Nematova",
					FirstName:      "Ildora",
					MiddleName:     "Nozimjon qizi",
					Birthdate:      "2016-03-17T00:00:00Z",
					INA:            "I-NA No 0709972",
					Address:        "Uychi tumani",
					EnrollmentDate: "2026-09-01T00:00:00Z",
					Parents: []socialPassportParent{
						{
							LastName:   "Jorayev",
							FirstName:  "Nozimjon",
							MiddleName: "Nematovich",
							Passport:   "AD9032529",
							Phone:      "+998901234567",
							Relation:   "ota",
						},
						{
							LastName:   "Salimova",
							FirstName:  "Odina",
							MiddleName: "Ikromovna",
							Passport:   "AE1915251",
							Phone:      "",
							Relation:   "ona",
						},
					},
				},
				{
					ID:             102,
					LastName:       "Karimov",
					FirstName:      "Ali",
					MiddleName:     "",
					Birthdate:      "2016-10-30",
					INA:            "I-NA 0753514",
					Address:        "Namangan shahar",
					EnrollmentDate: "2026-09-01",
					Parents: []socialPassportParent{
						{
							LastName:  "Karimova",
							FirstName: "Malika",
							Phone:     "+998911112233",
							Relation:  "vasiy",
						},
					},
				},
			},
		},
		{
			ID:       2,
			Name:     "5-B",
			Students: []*socialPassportStudent{},
		},
	}

	f := buildSocialPassportWorkbook("IBRAT PRIVATE SCHOOL", "2026/2027", classes)
	defer f.Close()

	sheets := f.GetSheetList()
	if len(sheets) != 2 || sheets[0] != "4-A" || sheets[1] != "5-B" {
		t.Fatalf("unexpected sheets: %v", sheets)
	}

	// Verify Row 1 title
	title, err := f.GetCellValue("4-A", "A1")
	if err != nil {
		t.Fatalf("read A1: %v", err)
	}
	wantTitle := `"IBRAT PRIVATE SCHOOL" maktabining o'quvchilarining ijtimoiy pasporti`
	if title != wantTitle {
		t.Fatalf("A1 = %q, want %q", title, wantTitle)
	}

	// Verify Row 2 is blank
	row2, _ := f.GetCellValue("4-A", "A2")
	if row2 != "" {
		t.Fatalf("A2 = %q, want empty", row2)
	}

	// Verify Row 3 headers (A3:P3)
	wantHeaders := []string{
		"№",
		"sinf",
		"Familiya ismi sharifi",
		"tug'ilgan sanasi",
		"Metrika  (pasport) seriyasi va raqami",
		"Yashash manzili",
		"Otasining familiya va ismi",
		"Otasining pasport seriya va raqami",
		"Otasining tel raqami",
		"Onasi",
		"Onasining pasport seriya va raqami",
		"Onasining tel raqami",
		"Kimning qaramog'ida",
		"Vasiylikka olingan shaxsning tel raqami",
		"Ijtimoiy yagona reestrda ruyhatda turishi",
		"Maktabga kirish sanasi",
	}
	cols := []string{"A", "B", "C", "D", "E", "F", "G", "H", "I", "J", "K", "L", "M", "N", "O", "P"}
	for i, col := range cols {
		got, _ := f.GetCellValue("4-A", col+"3")
		if got != wantHeaders[i] {
			t.Fatalf("%s3 = %q, want %q", col, got, wantHeaders[i])
		}
	}

	// Verify Row 4 (student 1 with father + mother)
	checksRow4 := map[string]string{
		"A4": "1",
		"B4": "4-A 2026/2027",
		"C4": "Nematova Ildora Nozimjon qizi",
		"D4": "17.03.2016",
		"E4": "I-NA No 0709972",
		"F4": "Uychi tumani",
		"G4": "Jorayev Nozimjon Nematovich",
		"H4": "AD9032529",
		"I4": "+998901234567",
		"J4": "Salimova Odina Ikromovna",
		"K4": "AE1915251",
		"L4": "",
		"M4": "ota-onasi",
		"N4": "",
		"O4": "",
		"P4": "2026-09-01",
	}
	for cell, want := range checksRow4 {
		got, _ := f.GetCellValue("4-A", cell)
		if got != want {
			t.Errorf("4-A!%s = %q, want %q", cell, got, want)
		}
	}

	// Verify Row 5 (student 2 with guardian only)
	checksRow5 := map[string]string{
		"A5": "2",
		"C5": "Karimov Ali",
		"D5": "30.10.2016",
		"M5": "vasiy",
		"N5": "+998911112233",
		"O5": "",
		"P5": "2026-09-01",
	}
	for cell, want := range checksRow5 {
		got, _ := f.GetCellValue("4-A", cell)
		if got != want {
			t.Errorf("4-A!%s = %q, want %q", cell, got, want)
		}
	}
}
