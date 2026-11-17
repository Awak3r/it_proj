package main

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"fmt"
	"math/big"
	"mime/multipart"
	"net/http"
	"sort"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/xuri/excelize/v2"
)

type exportStudent struct {
	id      int64
	name    string
	grade   map[int64]*int // lab_id -> value (nil = absent)
	average *float64
	final   *int
	passed  int
	total   int
}

type exportLab struct {
	id         int64
	number     int
	name       string
	weightText string
	required   bool
	archived   bool
}

// exportGradebook builds an .xlsx workbook for one subject+group. Static server
// results use exact PostgreSQL arithmetic; separate editable Excel formulas are
// explicitly approximate. Both apply the same grading rules:
//   - required lab without a grade counts as 2 and blocks the final hint
//   - optional lab without a grade is excluded entirely (weight too)
//   - archived labs are excluded
//   - final hint uses exact unrounded mean, half-up rounded to an integer
//   - average is shown with two decimals
//
// Formulas are embedded so the owner can continue calculating in Excel.
func (s *server) exportGradebook(w http.ResponseWriter, r *http.Request, uid int64) {
	ctx := r.Context()
	subjectID, e := strconv.ParseInt(r.URL.Query().Get("subject_id"), 10, 64)
	if e != nil || subjectID <= 0 {
		writeError(w, fail("Нужен subject_id"))
		return
	}
	groupID, e := strconv.ParseInt(r.URL.Query().Get("group_id"), 10, 64)
	if e != nil || groupID <= 0 {
		writeError(w, fail("Нужен group_id"))
		return
	}
	tx, e := s.db.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if e != nil {
		writeError(w, e)
		return
	}
	defer tx.Rollback(ctx)

	if !s.allowed(ctx, tx, uid) {
		writeError(w, forbidden())
		return
	}

	if !exists(ctx, tx, "SELECT EXISTS(SELECT 1 FROM groups g, subjects s WHERE g.id=$1 AND s.id=$2)", groupID, subjectID) {
		writeError(w, fail("Группа или предмет не найдены"))
		return
	}

	if err := requireCurriculum(ctx, tx, subjectID, groupID, false); err != nil {
		writeError(w, err)
		return
	}

	var labList []exportLab
	rows, e := tx.Query(ctx, `
		SELECT l.id,l.number,l.name,l.weight::text,l.required,l.archived
		FROM labs l
		WHERE l.subject_id=$1 AND l.group_id=$2 AND NOT l.archived
		ORDER BY l.number,l.id`, subjectID, groupID)
	if e != nil {
		writeError(w, e)
		return
	}
	for rows.Next() {
		var l exportLab
		var wt sql.NullString
		if e := rows.Scan(&l.id, &l.number, &l.name, &wt, &l.required, &l.archived); e != nil {
			rows.Close()
			writeError(w, e)
			return
		}
		l.weightText = wt.String
		labList = append(labList, l)
	}
	rows.Close()
	if e = rows.Err(); e != nil {
		writeError(w, e)
		return
	}

	var studentList []exportStudent
	rows, e = tx.Query(ctx, `
		SELECT u.id,u.name
		FROM users u
		WHERE u.group_id=$1 AND NOT u.teacher
		ORDER BY u.name,u.id`, groupID)
	if e != nil {
		writeError(w, e)
		return
	}
	for rows.Next() {
		var st exportStudent
		if e := rows.Scan(&st.id, &st.name); e != nil {
			rows.Close()
			writeError(w, e)
			return
		}
		st.grade = map[int64]*int{}
		studentList = append(studentList, st)
	}
	rows.Close()
	if e = rows.Err(); e != nil {
		writeError(w, e)
		return
	}

	rows, e = tx.Query(ctx, `
		SELECT g.student_id,g.lab_id,g.value
		FROM grades g
		JOIN labs l ON l.id=g.lab_id
		WHERE l.subject_id=$1 AND l.group_id=$2 AND NOT l.archived`, subjectID, groupID)
	if e != nil {
		writeError(w, e)
		return
	}
	for rows.Next() {
		var studentID, labID int64
		var value sql.NullInt64
		if e := rows.Scan(&studentID, &labID, &value); e != nil {
			rows.Close()
			writeError(w, e)
			return
		}
		if st, ok := studentByID(studentList, studentID); ok {
			if value.Valid {
				v := int(value.Int64)
				st.grade[labID] = &v
			} else {
				st.grade[labID] = nil
			}
		}
	}
	rows.Close()
	if e = rows.Err(); e != nil {
		writeError(w, e)
		return
	}

	rows, e = tx.Query(ctx, gradingCTE+` SELECT student_id,average,final_hint,required_passed,required_total FROM summaries WHERE subject_id=$3 AND group_id=$4`, uid, s.roots[uid], subjectID, groupID)
	if e != nil {
		writeError(w, e)
		return
	}
	for rows.Next() {
		var id int64
		var average *float64
		var final *int
		var passed, total int
		if e = rows.Scan(&id, &average, &final, &passed, &total); e != nil {
			rows.Close()
			writeError(w, e)
			return
		}
		if st, ok := studentByID(studentList, id); ok {
			st.average, st.final, st.passed, st.total = average, final, passed, total
		}
	}
	rows.Close()
	if e = rows.Err(); e != nil {
		writeError(w, e)
		return
	}
	if len(labList)+7 > 16384 || len(studentList)+1 > 1048576 {
		writeError(w, fail("Ведомость превышает лимит Excel: максимум 16377 работ и 1048575 студентов. Разделите ведомость перед экспортом"))
		return
	}

	if e = tx.Commit(ctx); e != nil {
		writeError(w, e)
		return
	}

	sort.Slice(studentList, func(i, j int) bool {
		if studentList[i].name != studentList[j].name {
			return studentList[i].name < studentList[j].name
		}
		return studentList[i].id < studentList[j].id
	})

	f := excelize.NewFile()
	defer f.Close()
	sheet := "Ведомость"
	f.SetSheetName("Sheet1", sheet)

	// Static authoritative results do not depend on unsupported formula caches.
	f.NewSheet("Инструкция")
	f.SetCellStr("Инструкция", "A1", "Серверные средний и итог — точный снимок при экспорте; не меняются при редактировании Excel.")
	f.SetCellStr("Инструкция", "A2", "Редактируйте оценки в Ведомость и нормированные веса в Веса (строка 2). Формулы Excel пересчитываются при открытии.")
	f.SetCellStr("Инструкция", "A3", "ВНИМАНИЕ: Excel использует примерно 15 значащих цифр. Округление и очень малые относительные веса могут изменить средний/итог. Расчёт Excel приблизительный, не авторитетный, даже для обычных весов.")
	f.SetCellStr("Инструкция", "A4", "Точные исходные веса сохранены текстом в Веса (строка 1). Строка 2: веса разделены на максимальный; слишком малые для Excel значения заменены на 0. Для точного пересчёта сохраните изменения в приложении и экспортируйте заново.")
	instructionStyle, _ := f.NewStyle(&excelize.Style{Alignment: &excelize.Alignment{WrapText: true, Vertical: "top"}})
	f.SetColWidth("Инструкция", "A", "A", 110)
	f.SetCellStyle("Инструкция", "A1", "A4", instructionStyle)
	for row := 1; row <= 4; row++ {
		f.SetRowHeight("Инструкция", row, 60)
	}
	for _, helper := range []string{"Веса", "Числитель", "Знаменатель", "Сдано"} {
		f.NewSheet(helper)
	}
	maxWeight := new(big.Rat)
	for _, l := range labList {
		weight, _ := new(big.Rat).SetString(l.weightText)
		if weight.Cmp(maxWeight) > 0 {
			maxWeight.Set(weight)
		}
	}
	headers := []any{"Студент"}
	for i, l := range labList {
		headers = append(headers, fmt.Sprintf("ЛР %d · %s", l.number, l.name))
		col, _ := excelize.ColumnNumberToName(i + 2)
		f.SetCellStr("Веса", col+"1", l.weightText)
		weight, _ := new(big.Rat).SetString(l.weightText)
		normalized, _ := new(big.Rat).Quo(weight, maxWeight).Float64()
		// Excel does not support subnormal IEEE values.
		if normalized < 2.2250738585072014e-308 {
			normalized = 0
		}
		f.SetCellValue("Веса", col+"2", normalized)
		if l.required {
			f.SetCellInt("Веса", col+"3", 1)
		} else {
			f.SetCellInt("Веса", col+"3", 0)
		}
	}
	f.SetCellStr("Веса", "A1", "Точные веса (текст)")
	f.SetCellStr("Веса", "A2", "Веса Excel (изменяемые)")
	f.SetCellStr("Веса", "A3", "Обязательность: 1/0")
	headers = append(headers, "Средний (сервер)", "Итог (сервер)", "Сдано / всего (сервер)", "Средний (Excel, прибл.)", "Итог (Excel, прибл.)", "Сдано / всего (Excel)")
	headerStyle, _ := f.NewStyle(&excelize.Style{Font: &excelize.Font{Bold: true}})
	avgStyle, _ := f.NewStyle(&excelize.Style{NumFmt: 2})
	for i, h := range headers {
		cell, _ := excelize.CoordinatesToCellName(i+1, 1)
		f.SetCellValue(sheet, cell, h)
		f.SetCellStyle(sheet, cell, cell, headerStyle)
		col, _ := excelize.ColumnNumberToName(i + 1)
		f.SetColWidth(sheet, col, col, 26)
	}
	for i, st := range studentList {
		row := i + 2
		f.SetCellStr(sheet, fmt.Sprintf("A%d", row), st.name)
		for _, helper := range []string{"Числитель", "Знаменатель", "Сдано"} {
			f.SetCellStr(helper, fmt.Sprintf("A%d", row), st.name)
		}
		for j, l := range labList {
			col, _ := excelize.ColumnNumberToName(j + 2)
			cell := fmt.Sprintf("%s%d", col, row)
			if v := st.grade[l.id]; v != nil {
				f.SetCellInt(sheet, cell, int64(*v))
			}
			grade := "'Ведомость'!" + cell
			weight := "'Веса'!" + col + "$2"
			required := "'Веса'!" + col + "$3"
			f.SetCellFormula("Числитель", cell, fmt.Sprintf("IF(%s=\"\",IF(%s=1,2*%s,0),%s*%s)", grade, required, weight, grade, weight))
			f.SetCellFormula("Знаменатель", cell, fmt.Sprintf("IF(OR(%s=1,%s<>\"\"),%s,0)", required, grade, weight))
			f.SetCellFormula("Сдано", cell, fmt.Sprintf("IF(AND(%s=1,%s<>\"\",%s>=3),1,0)", required, grade, grade))
		}
		put := func(offset int, value any) string {
			cell, _ := excelize.CoordinatesToCellName(len(labList)+offset, row)
			if value != nil {
				f.SetCellValue(sheet, cell, value)
			}
			return cell
		}
		avgCell := put(2, nil)
		if st.average != nil {
			f.SetCellValue(sheet, avgCell, *st.average)
		}
		f.SetCellStyle(sheet, avgCell, avgCell, avgStyle)
		final := any("Нет данных")
		if st.final != nil {
			final = *st.final
		} else if st.average != nil {
			final = "Не все обязательные работы сданы"
		}
		put(3, final)
		put(4, fmt.Sprintf("%d / %d", st.passed, st.total))
		lastCol, _ := excelize.ColumnNumberToName(len(labList) + 1)
		num, den, passed, total := "0", "0", "0", "0"
		if len(labList) > 0 {
			rangeRef := fmt.Sprintf("B%d:%s%d", row, lastCol, row)
			num = "SUM('Числитель'!" + rangeRef + ")"
			den = "SUM('Знаменатель'!" + rangeRef + ")"
			passed = "SUM('Сдано'!" + rangeRef + ")"
			total = "SUM('Веса'!B3:" + lastCol + "3)"
		}
		f.SetCellFormula(sheet, put(5, nil), fmt.Sprintf("IF(%s=0,\"\",ROUND(%s/%s,2))", den, num, den))
		f.SetCellFormula(sheet, put(6, nil), fmt.Sprintf("IF(%s=0,\"Нет данных\",IF(%s=%s,ROUND(%s/%s,0),\"Не все обязательные работы сданы\"))", den, passed, total, num, den))
		f.SetCellFormula(sheet, put(7, nil), fmt.Sprintf("%s&\" / \"&%s", passed, total))
	}
	fullCalc := true
	f.SetCalcProps(&excelize.CalcPropsOptions{FullCalcOnLoad: &fullCalc})

	if s.token == "" {
		writeError(w, fail("Отправка недоступна: бот не настроен"))
		return
	}
	var body bytes.Buffer
	form := multipart.NewWriter(&body)
	if e = form.WriteField("chat_id", strconv.FormatInt(uid, 10)); e != nil {
		writeError(w, e)
		return
	}
	part, e := form.CreateFormFile("document", fmt.Sprintf("labturn_gradebook_%d_%d.xlsx", subjectID, groupID))
	if e != nil {
		writeError(w, e)
		return
	}
	if e = f.Write(part); e != nil {
		writeError(w, e)
		return
	}
	if e = form.Close(); e != nil {
		writeError(w, e)
		return
	}
	req, e := http.NewRequestWithContext(ctx, http.MethodPost, "https://api.telegram.org/bot"+s.token+"/sendDocument", &body)
	if e != nil {
		writeError(w, fail("Не удалось подготовить отправку ведомости"))
		return
	}
	req.Header.Set("Content-Type", form.FormDataContentType())
	client := &http.Client{Timeout: 45 * time.Second}
	response, e := client.Do(req)
	if e != nil {
		writeError(w, fail("Telegram не подтвердил отправку. Проверьте личный чат с ботом перед повтором"))
		return
	}
	defer response.Body.Close()
	var result struct {
		OK        bool `json:"ok"`
		ErrorCode int  `json:"error_code"`
	}
	if e = json.NewDecoder(response.Body).Decode(&result); e != nil {
		writeError(w, fail("Telegram не подтвердил отправку. Проверьте личный чат с ботом перед повтором"))
		return
	}
	if response.StatusCode != http.StatusOK || !result.OK {
		message := "Не удалось отправить ведомость через Telegram. Попробуйте позже"
		if result.ErrorCode == 403 || result.ErrorCode == 400 {
			message = "Откройте личный чат с @labturn_bot, нажмите Старт и разрешите боту отправлять сообщения, затем повторите экспорт"
		}
		writeError(w, fail(message))
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func studentByID(list []exportStudent, id int64) (*exportStudent, bool) {
	for i := range list {
		if list[i].id == id {
			return &list[i], true
		}
	}
	return nil, false
}
