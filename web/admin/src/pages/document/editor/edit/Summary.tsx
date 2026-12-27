import { putApiV1NodeDetail, V1NodeDetailResp } from '@/request';
import {
  createNodeSummaryStream,
  subscribeNodeSummaryStream,
  type StreamSummaryEvent,
} from '@/request/nodeStream';
import { useAppSelector } from '@/store';
import SSEClient from '@/utils/fetch';
import { message, Modal } from '@ctzhian/ui';
import { Button, CircularProgress, Stack, TextField } from '@mui/material';
import { useEffect, useRef, useState } from 'react';
import { useOutletContext } from 'react-router';
import { WrapContext } from '..';
import { IconDJzhinengzhaiyao } from '@panda-wiki/icons';

interface SummaryProps {
  open: boolean;
  onClose: () => void;
  updateDetail: (detail: V1NodeDetailResp) => void;
}

const Summary = ({ open, onClose, updateDetail }: SummaryProps) => {
  const { kb_id } = useAppSelector(state => state.config);
  const { nodeDetail } = useOutletContext<WrapContext>();
  const [summary, setSummary] = useState(nodeDetail?.meta?.summary || '');
  const [generating, setGenerating] = useState(false);
  const [saving, setSaving] = useState(false);
  const [edit, setEdit] = useState(false);
  const sseClientRef = useRef<SSEClient<StreamSummaryEvent> | null>(null);

  const handleClose = () => {
    sseClientRef.current?.unsubscribe();
    setGenerating(false);
    setEdit(false);
    setSummary('');
    onClose();
  };

  const createSummary = () => {
    if (!nodeDetail) return;
    const previousSummary = summary;
    const previousEdit = edit;
    // 先清理旧订阅再开启新请求状态，避免旧请求回调误清 loading（F24）。
    sseClientRef.current?.unsubscribe();
    setGenerating(true);
    setSummary('');
    setEdit(false);
    sseClientRef.current = createNodeSummaryStream({
      onComplete: () => {
        setGenerating(false);
        setEdit(true);
      },
      onError: error => {
        setGenerating(false);
        setSummary(previousSummary);
        setEdit(previousEdit);
        message.error(error.message || '生成摘要失败');
      },
    });
    subscribeNodeSummaryStream(
      sseClientRef.current,
      { kb_id, ids: [nodeDetail.id!] },
      event => {
        if (event.type === 'data') {
          setSummary(prev => prev + (event.content || ''));
          return;
        }
        if (event.type === 'done') {
          setGenerating(false);
          setEdit(true);
          return;
        }
        if (event.type === 'error') {
          setGenerating(false);
          setSummary(previousSummary);
          setEdit(previousEdit);
          message.error(event.content || event.error || '生成摘要失败');
          sseClientRef.current?.unsubscribe();
        }
      },
    );
  };

  useEffect(() => {
    if (open) {
      setGenerating(false);
      setEdit(false);
      setSummary(nodeDetail?.meta?.summary || '');
    } else {
      sseClientRef.current?.unsubscribe();
      setGenerating(false);
    }
  }, [open, nodeDetail]);

  useEffect(() => {
    return () => {
      sseClientRef.current?.unsubscribe();
    };
  }, []);

  return (
    <Modal
      open={open}
      onCancel={handleClose}
      title='智能摘要'
      okText='保存'
      okButtonProps={{
        loading: saving,
        disabled: generating || saving || !edit,
      }}
      onOk={() => {
        if (!nodeDetail) return;
        setSaving(true);
        updateDetail({
          meta: {
            ...nodeDetail?.meta,
            summary,
          },
        });
        putApiV1NodeDetail({
          id: nodeDetail.id!,
          kb_id,
          nav_id: nodeDetail.nav_id || '',
          summary,
        })
          .then(() => {
            message.success('保存成功');
            handleClose();
          })
          .finally(() => {
            setSaving(false);
          });
      }}
    >
      <Stack gap={2}>
        <TextField
          autoFocus
          multiline
          disabled={generating || saving}
          rows={10}
          fullWidth
          value={summary}
          onChange={e => {
            setSummary(e.target.value);
            setEdit(true);
          }}
          placeholder='请输入摘要'
        />
        <Button
          fullWidth
          variant='outlined'
          onClick={createSummary}
          disabled={generating || saving}
          startIcon={
            generating ? (
              <CircularProgress size={16} />
            ) : (
              <IconDJzhinengzhaiyao sx={{ fontSize: 16 }} />
            )
          }
        >
          点击此处，AI 自动生成摘要
        </Button>
      </Stack>
    </Modal>
  );
};

export default Summary;
