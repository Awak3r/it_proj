import { useEffect, useRef, useState } from "react";
import { Bell } from "lucide-react";

const botURL = "https://t.me/labturn_bot";
const messages = {
  pending: "Подтвердите разрешение в Telegram.",
  granted: "Бот может присылать уведомления о вашей очереди в личный чат.",
  denied: "Разрешение не выдано. Можно попробовать ещё раз или запустить бота в личном чате.",
  timeout: "Telegram пока не подтвердил разрешение. Попробуйте ещё раз или запустите бота в личном чате.",
  unavailable: "Не удалось запросить разрешение в Telegram. Откройте личный чат с ботом и нажмите «Запустить».",
};

type Status = keyof typeof messages;

export function QueueNotifications() {
  const telegram = window.Telegram?.WebApp;
  const supported = typeof telegram?.requestWriteAccess === "function";
  const [status, setStatus] = useState<Status>();
  const attempt = useRef(0);
  const timer = useRef<ReturnType<typeof setTimeout> | undefined>(undefined);

  useEffect(() => () => {
    attempt.current++;
    clearTimeout(timer.current);
  }, []);

  if (!supported && !telegram?.initData) return null;
  const currentStatus = status ?? (supported ? undefined : "unavailable");

  function requestPermission() {
    if (!telegram?.requestWriteAccess || timer.current !== undefined) return;
    const id = ++attempt.current;
    setStatus("pending");
    timer.current = setTimeout(() => {
      timer.current = undefined;
      setStatus("timeout");
    }, 15000);

    function finish(result: Status) {
      if (id !== attempt.current) return;
      attempt.current++;
      clearTimeout(timer.current);
      timer.current = undefined;
      setStatus(result);
    }

    try {
      telegram.requestWriteAccess((granted) => finish(granted ? "granted" : "denied"));
    } catch {
      finish("unavailable");
    }
  }

  return (
    <div>
      {supported && currentStatus !== "granted" && (
        <button type="button" className="link" disabled={currentStatus === "pending"} onClick={requestPermission}>
          <Bell size={16} /> Разрешить сообщения от бота
        </button>
      )}
      <div role="status" className="footnote">
        {currentStatus && messages[currentStatus]}
      </div>
      {(currentStatus === "denied" || currentStatus === "timeout" || currentStatus === "unavailable") && (
        <a
          href={botURL}
          target="_blank"
          rel="noreferrer"
          onClick={(event) => {
            if (!telegram?.openTelegramLink) return;
            try {
              telegram.openTelegramLink(botURL);
              event.preventDefault();
            } catch {
              // Let the browser follow the link when the bridge is unavailable.
            }
          }}
        >
          Открыть чат с ботом
        </a>
      )}
    </div>
  );
}
