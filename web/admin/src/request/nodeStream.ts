import SSEClient from '@/utils/fetch';
import { DomainNodeSummaryReq } from '@/request/types';

export type StreamSummaryEvent = {
  type: 'data' | 'done' | 'error';
  content?: string;
  error?: string;
};

type SummaryStreamState = {
  receivedDone: boolean;
  receivedError: boolean;
  abortedByClient: boolean;
};

const streamStates = new WeakMap<
  SSEClient<StreamSummaryEvent>,
  SummaryStreamState
>();

export const createNodeSummaryStream = (options?: {
  onOpen?: () => void;
  onError?: (error: Error) => void;
  onComplete?: () => void;
}) => {
  const state: SummaryStreamState = {
    receivedDone: false,
    receivedError: false,
    abortedByClient: false,
  };

  const client = new SSEClient<StreamSummaryEvent>({
    url: '/api/v1/node/summary/stream',
    responseMode: 'sse-json',
    onOpen: options?.onOpen,
    onError: error => {
      if (state.abortedByClient) {
        return;
      }
      state.receivedError = true;
      options?.onError?.(error);
    },
    onComplete: () => {
      // 主动取消或已报错时不再派发 onComplete，避免旧订阅清理误关新请求 loading（F24）。
      if (state.abortedByClient || state.receivedError) {
        return;
      }
      // 仅收到协议 done 事件才判成功；未收到 done 就 EOF 视为连接异常中断（F15）。
      if (!state.receivedDone) {
        state.receivedError = true;
        options?.onError?.(
          new Error('摘要生成连接意外中断（未收到完成信号），请重试'),
        );
        return;
      }
      options?.onComplete?.();
    },
  });

  const origUnsubscribe = client.unsubscribe.bind(client);
  client.unsubscribe = () => {
    state.abortedByClient = true;
    origUnsubscribe();
  };

  streamStates.set(client, state);
  return client;
};

export const subscribeNodeSummaryStream = (
  client: SSEClient<StreamSummaryEvent>,
  body: DomainNodeSummaryReq,
  onMessage: (event: StreamSummaryEvent) => void,
) => {
  const state = streamStates.get(client);
  if (state) {
    state.receivedDone = false;
    state.receivedError = false;
    state.abortedByClient = false;
  }

  client.subscribe(JSON.stringify(body), event => {
    if (state?.abortedByClient) {
      return;
    }
    if (state) {
      if (event.type === 'done') {
        state.receivedDone = true;
      } else if (event.type === 'error') {
        state.receivedError = true;
      }
    }
    onMessage(event);
  });
};
