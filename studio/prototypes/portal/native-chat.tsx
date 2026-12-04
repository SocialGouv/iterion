import { useState } from "react";
import AssistantTextCard from "@/components/Runs/conversation/AssistantTextCard";
import NodeOutputCard from "@/components/Runs/conversation/NodeOutputCard";
import { Button, Textarea } from "@/components/ui";
import type { ChatProps } from "./scenario";

export default function NativeChat({ scenario, state }: ChatProps) {
  const [text, setText] = useState("");
  return <section aria-label="Conversation" className="transcript">
    {scenario.messages().map(message => {
      switch (message.kind) {
        case "assistant-text": return <AssistantTextCard key={message.id} message={message} />;
        case "node-output": return <NodeOutputCard key={message.id} message={message} />;
        case "user-message": return <div key={message.id} className="user-message">{message.text}</div>;
        case "human-question": return message.status === "answered" ? <div key={message.id} className="user-message">{message.userReply}</div> : null;
        default: return null;
      }
    })}
    <form onSubmit={e => { e.preventDefault(); scenario.start(text); }} className="composer">
      <label htmlFor="native-mission">Mission</label>
      <Textarea id="native-mission" value={text} onChange={e => setText(e.target.value)} disabled={state.phase !== "ready"} placeholder="Prépare une veille à partir du document" />
      <Button type="submit" disabled={state.phase !== "ready" || !state.file || !text.trim()}>Confier la mission</Button>
    </form>
  </section>;
}
