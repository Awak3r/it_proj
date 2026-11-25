import { memo, useCallback, useMemo, useRef } from "react";
import type { State, Lab, Grade, GradeSummary, User } from "./types";
import { GradeSummaryCells } from "./GradeSummaryCells";

type Pending = Record<string, { value: string }>;
type Save = (user: number, lab: number, value: string, version: number) => void;
type RowProps = {
  user: User; labs: Lab[]; grades: (Grade | undefined)[];
  edits: ({ value: string } | undefined)[]; summary?: GradeSummary;
  me: number; canGrade: boolean; signature: string; save: Save;
};
const GradebookRow = memo(function GradebookRow({ user, labs, grades, edits, summary, me, canGrade, save }: RowProps) {
  const done = grades.filter((grade) => (grade?.value ?? 0) >= 3).length;
  return <tr>
    <td><div className="student-name">{user.name || "Без имени"}{user.id === me && <small>вы</small>}</div></td>
    {labs.map((lab, index) => {
      const grade = grades[index], edit = edits[index];
      return <td key={lab.id}>{canGrade ? <select
        aria-label={`${user.name}, ЛР ${lab.number}`}
        className={`grade grade-${edit?.value ?? grade?.value ?? "empty"}`}
        disabled={!!edit} value={edit?.value ?? grade?.value ?? ""}
        onChange={(event) => save(user.id, lab.id, event.target.value, grade?.version || 0)}
      >{["", 2, 3, 4, 5].map((value) => <option key={value} value={value}>{value === "" ? "—" : value}</option>)}</select>
        : <span className={`grade grade-${grade?.value ?? "empty"}`}>{grade?.value ?? "—"}</span>}</td>;
    })}
    <td><div className="progress-label" title="Все активные работы, включая необязательные. Необязательные работы не блокируют итог.">{done} / {labs.length}<small>осталось {labs.length - done}</small></div></td>
    <GradeSummaryCells summary={summary} pending={edits.some(Boolean)} />
  </tr>;
}, (previous, next) => previous.signature === next.signature && previous.me === next.me && previous.canGrade === next.canGrade);

export function GradebookTable({ data, group, subject, pending, me, canGrade, onSave, onEdit }: {
  data: State; group: number; subject: number; pending: Pending; me: number; canGrade: boolean; onSave: Save; onEdit: (lab: Lab) => void;
}) {
  const saveRef = useRef(onSave);
  saveRef.current = onSave;
  const save = useCallback<Save>((...args) => saveRef.current(...args), []);
  const index = useMemo(() => new Map(data.grades.map((grade) => [`${grade.student_id}:${grade.lab_id}`, grade])), [data.grades]);
  const summaries = useMemo(() => new Map((data.grade_summaries ?? []).map((summary) => [`${summary.student_id}:${summary.group_id}:${summary.subject_id}`, summary])), [data.grade_summaries]);
  const labs = useMemo(() => data.labs.filter((lab) => lab.group_id === group && lab.subject_id === subject && !lab.archived), [data.labs, group, subject]);
  const students = useMemo(() => data.users.filter((user) => !user.teacher && user.group_id === group), [data.users, group]);
  const labSignature = JSON.stringify(labs);
  return <div className="table-wrap"><table>
    <thead><tr><th>Студент</th>{labs.map((lab) => <th key={lab.id}><button className="lab-heading" title={lab.name} disabled={!canGrade} onClick={() => onEdit(lab)}>
      ЛР {lab.number}<small>{lab.name}</small><small className="lab-policy">Вес: {lab.weight_text ?? lab.weight ?? 1} · {lab.required === false ? "необязательная" : "обязательная"}</small>
    </button></th>)}<th>Прогресс</th><th>Средний балл</th><th>Итог (подсказка)</th></tr></thead>
    <tbody>{students.map((user) => {
      const grades = labs.map((lab) => index.get(`${user.id}:${lab.id}`));
      const edits = labs.map((lab) => pending[`${user.id}-${lab.id}`]);
      const summary = summaries.get(`${user.id}:${group}:${subject}`);
      // Compare visible values, not snapshot object identities: unrelated SSE
      // updates and another student's pending cell must not rebuild this row.
      const signature = JSON.stringify([user.id, user.name, labSignature, grades, edits.map((edit) => edit ? edit.value : null), summary]);
      return <GradebookRow key={user.id} {...{ user, labs, grades, edits, summary, me, canGrade, signature, save }} />;
    })}</tbody>
  </table></div>;
}
