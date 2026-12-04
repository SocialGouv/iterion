import type { ReactNode } from "react";
import { Input } from "@/components/ui/Input";
import { Textarea } from "@/components/ui/Textarea";
import { Select } from "@/components/ui/Select";
import { Card } from "@/components/ui/Card";
import type { Field } from "./rich-model";

export function Panel({ title, children }: { title: string; children: ReactNode }) {
  return <Card className="rich-panel"><h2>{title}</h2>{children}</Card>;
}
export function Metric({ label, value }: { label: string; value: string }) {
  return <Card className="rich-metric"><span>{label}</span><strong>{value}</strong></Card>;
}
export function RichField({ field, value, disabled = false, error = "", onChange }: { field: Field; value: string; disabled?: boolean; error?: string; onChange: (value: string) => void }) {
  const id = `rich-${field.key}`;
  const props = { id, value, disabled, "aria-invalid": !!error, "aria-describedby": `${id}-help`, onChange: (event: React.ChangeEvent<HTMLInputElement | HTMLTextAreaElement | HTMLSelectElement>) => onChange(event.target.value) };
  return <div className="rich-field"><label htmlFor={id}>{field.label}</label>
    {field.kind === "select" ? <Select {...props}>{field.options?.map(option => <option key={option.value} value={option.value}>{option.label}</option>)}</Select>
      : field.kind === "textarea" ? <Textarea {...props} rows={3} /> : <Input {...props} type={field.kind === "number" ? "number" : "text"} step="any" />}
    <small id={`${id}-help`} className={error ? "field-error" : ""}>{error || field.help || ""}</small>
  </div>;
}
