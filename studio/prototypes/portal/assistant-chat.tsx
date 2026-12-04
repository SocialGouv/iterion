import { useMemo } from "react";
import { AssistantRuntimeProvider, useExternalStoreRuntime, ThreadPrimitive, MessagePrimitive, ComposerPrimitive, MessageNotSentError, type ThreadMessageLike } from "@assistant-ui/react";
import MarkdownText from "@/components/Runs/conversation/MarkdownText";
import { prettyMd } from "@/components/Runs/conversation/NodeOutputCard";
import type { ChatProps } from "./scenario";

function Message() {
  return <MessagePrimitive.Root className="aui-message"><MessagePrimitive.Parts components={{ Text: ({ text }) => <MarkdownText value={text} /> }} /></MessagePrimitive.Root>;
}
export default function AssistantChat({ scenario, state }: ChatProps) {
  const messages = useMemo((): ThreadMessageLike[] => scenario.messages().flatMap(message => {
    let text: string; let role: "user" | "assistant" = "assistant";
    switch (message.kind) {
      case "assistant-text": text = message.text; break;
      case "node-output": text = prettyMd(message.output); break;
      case "user-message": role = "user"; text = message.text; break;
      case "human-question": if (message.status !== "answered") return []; role = "user"; text = message.userReply ?? ""; break;
      default: return [];
    }
    return [{ id: message.id, role, content: [{ type: "text" as const, text }] }];
  }), [scenario, state.events]);
  const runtime = useExternalStoreRuntime({
    messages, convertMessage: (message: ThreadMessageLike) => message,
    isRunning: state.phase === "streaming",
    isDisabled: state.phase !== "ready",
    isSendDisabled: !state.file,
    onNew: async message => {
      const text = message.content.filter(part => part.type === "text").map(part => part.text).join("\n");
      if (!scenario.start(text)) throw new MessageNotSentError();
    },
  });
  return <AssistantRuntimeProvider runtime={runtime}><ThreadPrimitive.Root className="transcript" aria-label="Conversation">
    <ThreadPrimitive.Viewport><ThreadPrimitive.Messages components={{ UserMessage: Message, AssistantMessage: Message }} /></ThreadPrimitive.Viewport>
    <ComposerPrimitive.Root className="composer">
      <label htmlFor="aui-mission">Mission</label>
      <ComposerPrimitive.Input id="aui-mission" placeholder="Prépare une veille à partir du document" />
      <ComposerPrimitive.Send>Confier la mission</ComposerPrimitive.Send>
    </ComposerPrimitive.Root>
  </ThreadPrimitive.Root></AssistantRuntimeProvider>;
}
