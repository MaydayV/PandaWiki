import React, { useEffect, useImperativeHandle, useRef, Ref } from 'react';
import { Box, Stack, FormControlLabel, Checkbox } from '@mui/material';
import importDoc from '@/assets/images/init/import.png';
import { getApiV1NodeListGroupNav, postApiV1Node } from '@/request/Node';
import { INIT_DOC_DATA } from './initData';
import { useAppSelector } from '@/store';

interface Step3ImportProps {
  ref: Ref<{ onSubmit: () => Promise<Record<'id', string>[]> }>;
}

const Step3Import: React.FC<Step3ImportProps> = ({ ref }) => {
  const { kb_id } = useAppSelector(state => state.config);
  // 仅记录本次向导会话内真实新建成功的样例文档 ID；禁止仅按标题同名认领已有用户草稿（F16/F25/R2-F14）。
  const createdIdsRef = useRef<Record<number, string>>({});

  useEffect(() => {
    createdIdsRef.current = {};
  }, [kb_id]);

  const onSubmit = async () => {
    let nav_id = '';
    if (kb_id) {
      const res = await getApiV1NodeListGroupNav({ kb_id });
      const list = (res || []) as Array<{ nav_id?: string }>;
      nav_id = list?.[0]?.nav_id || '';
    }

    const results: Record<'id', string>[] = [];
    for (let idx = 0; idx < INIT_DOC_DATA.length; idx++) {
      const template = INIT_DOC_DATA[idx];
      const existingId = createdIdsRef.current[idx];
      if (existingId) {
        results.push({ id: existingId });
        continue;
      }
      const created = await postApiV1Node({
        ...template,
        kb_id,
        nav_id: nav_id || '',
      });
      const createdId = (
        created as Record<'id', string> | undefined
      )?.id?.trim();
      if (!createdId) {
        throw new Error(`创建样例文档「${template.name}」未返回有效节点 ID`);
      }
      createdIdsRef.current[idx] = createdId;
      results.push({ id: createdId });
    }
    return results;
  };

  useImperativeHandle(ref, () => ({
    onSubmit,
  }));

  return (
    <Stack gap={2} sx={{ textAlign: 'center', py: 4 }}>
      <Box component='img' src={importDoc} sx={{ width: '100%' }}></Box>
      <FormControlLabel
        control={
          <Checkbox
            checked
            sx={{ m: 1, color: 'rgba(50, 72, 242, 0.6) !important' }}
          />
        }
        label='导入样例文档'
      />
    </Stack>
  );
};

export default Step3Import;
