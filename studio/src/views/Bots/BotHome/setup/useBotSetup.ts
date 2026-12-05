import { useAuth } from "@/auth/AuthContext";
import { useQuery } from "@tanstack/react-query";

import { type BotSetup, botSetupKey, getBotSetup } from "@/api/botSetup";

/** The bot's setup read model, under the key every mutation of the flow
 *  invalidates. Shared by the checklist and the header's attention badge. */
export function useBotSetup(teamID: string, bot: string) {
  const { user } = useAuth();
  return useQuery<BotSetup>({
    queryKey: [...botSetupKey(teamID, bot), user?.id ?? "anonymous"],
    queryFn: () => getBotSetup(teamID, bot),
    enabled: !!teamID,
  });
}
