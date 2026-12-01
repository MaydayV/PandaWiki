'use client';

import { ITreeItem, KBDetail, NodeListItem, WidgetInfo } from '@/assets/type';
import { NavItem } from '@/utils/tree';
import { useMediaQuery } from '@mui/material';
import { useTheme } from '@mui/material/styles';
import {
  createContext,
  useContext,
  useEffect,
  useState,
  useSyncExternalStore,
  Dispatch,
  SetStateAction,
} from 'react';
import dayjs from 'dayjs';
import 'dayjs/locale/en';
import 'dayjs/locale/zh-cn';

import {
  LOCALE_COOKIE_NAME,
  Locale,
  resolveEffectiveLocale,
  toDayjsLocale,
} from '@/i18n/locale';
import { GithubComChaitinPandaWikiProApiShareV1AuthInfoResp } from '@/request/pro/types';

interface StoreContextType {
  authInfo?: GithubComChaitinPandaWikiProApiShareV1AuthInfoResp;
  widget?: WidgetInfo;
  kbDetail?: KBDetail;
  catalogShow?: boolean;
  tree?: ITreeItem[];
  themeMode?: 'light' | 'dark';
  mobile?: boolean;
  locale?: Locale;
  setLocale?: (locale: Locale) => void;
  nodeList?: NodeListItem[];
  setNodeList?: (list: NodeListItem[]) => void;
  setTree?: Dispatch<SetStateAction<ITreeItem[] | undefined>>;
  setCatalogShow?: (value: boolean) => void;
  catalogWidth?: number;
  setCatalogWidth?: (value: number) => void;
  qaModalOpen?: boolean;
  setQaModalOpen?: (value: boolean) => void;
  /** 栏目列表，多栏目时展示导航栏 */
  navList?: NavItem[];
  /** 当前选中的栏目 id */
  selectedNavId?: string;
  setSelectedNavId?: Dispatch<SetStateAction<string | undefined>>;
  /** 各栏目对应的文档列表 nav_id -> NodeListItem[] */
  navDataMap?: Record<string, NodeListItem[]>;
}

const CATALOG_WIDTH_STORAGE_KEY = 'CATALOG_WIDTH';
const catalogWidthListeners = new Set<() => void>();
let catalogWidthWindowBound = false;

function subscribeCatalogWidth(listener: () => void) {
  catalogWidthListeners.add(listener);
  if (typeof window !== 'undefined' && !catalogWidthWindowBound) {
    catalogWidthWindowBound = true;
    window.addEventListener('storage', event => {
      if (event.key === null || event.key === CATALOG_WIDTH_STORAGE_KEY) {
        catalogWidthListeners.forEach(cb => cb());
      }
    });
  }
  return () => {
    catalogWidthListeners.delete(listener);
  };
}

function getCatalogWidthSnapshot(): string | null {
  if (typeof window === 'undefined') return null;
  try {
    return window.localStorage.getItem(CATALOG_WIDTH_STORAGE_KEY);
  } catch {
    return null;
  }
}

function getCatalogWidthServerSnapshot(): string | null {
  return null;
}

export const StoreContext = createContext<StoreContextType | undefined>(
  undefined,
);

export const useStore = () => {
  const context = useContext(StoreContext);
  if (!context) {
    throw new Error('useStore must be used within a StoreProvider');
  }
  return context;
};

export default function StoreProvider({
  children,
  ...props
}: StoreContextType & { children: React.ReactNode }) {
  const context = useContext(StoreContext) || {};
  const {
    widget = context.widget,
    kbDetail = context.kbDetail,
    themeMode = context.themeMode,
    nodeList: initialNodeList = context.nodeList || [],
    mobile = context.mobile,
    authInfo = context.authInfo,
    tree: initialTree = context.tree || [],
  } = props;

  const catalogSettings = kbDetail?.settings?.catalog_settings;

  const savedCatalogWidth = useSyncExternalStore(
    subscribeCatalogWidth,
    getCatalogWidthSnapshot,
    getCatalogWidthServerSnapshot,
  );
  const catalogWidth =
    Number(savedCatalogWidth) > 0
      ? Number(savedCatalogWidth)
      : catalogSettings?.catalog_width || 260;
  const [nodeList, setNodeList] = useState<NodeListItem[] | undefined>(
    initialNodeList,
  );
  const [tree, setTree] = useState<ITreeItem[] | undefined>(initialTree);
  const [qaModalOpen, setQaModalOpen] = useState(false);
  const configuredLanguage =
    kbDetail?.settings?.language || widget?.settings?.language;
  const [localLocale, setLocalLocale] = useState<Locale>(() => {
    if (props.locale) return props.locale;
    if (context.locale) return context.locale;
    return resolveEffectiveLocale({ configuredLanguage });
  });

  const [prevPropLocale, setPrevPropLocale] = useState(props.locale);
  if (props.locale !== prevPropLocale) {
    setPrevPropLocale(props.locale);
    if (props.locale) {
      setLocalLocale(props.locale);
    }
  }

  const activeLocale =
    props.locale === undefined && context.locale ? context.locale : localLocale;

  const handleSetLocale = (nextLocale: Locale) => {
    if (context.setLocale && props.locale === undefined) {
      context.setLocale(nextLocale);
      return;
    }
    setLocalLocale(nextLocale);
    if (typeof document !== 'undefined') {
      document.cookie = `${LOCALE_COOKIE_NAME}=${nextLocale}; path=/; max-age=31536000; samesite=lax`;
      document.documentElement.lang = nextLocale;
    }
    dayjs.locale(toDayjsLocale(nextLocale));
  };

  const defaultCatalogShow = catalogSettings?.catalog_visible !== 2;
  const catalogShowKey = kbDetail
    ? `${kbDetail.name}:${kbDetail.base_url ?? ''}:${catalogSettings?.catalog_visible ?? ''}`
    : '';
  const [catalogShowState, setCatalogShowState] = useState<{
    key: string;
    value: boolean;
  }>({ key: catalogShowKey, value: defaultCatalogShow });
  const catalogShow =
    catalogShowState.key === catalogShowKey
      ? catalogShowState.value
      : defaultCatalogShow;
  const setCatalogShow = (value: boolean) => {
    setCatalogShowState({ key: catalogShowKey, value });
  };
  const theme = useTheme();
  const isMobile = useMediaQuery(theme.breakpoints.down('lg'), {
    defaultMatches: Boolean(mobile),
    noSsr: true,
  });

  useEffect(() => {
    dayjs.locale(toDayjsLocale(activeLocale));
    if (typeof document !== 'undefined') {
      document.documentElement.lang = activeLocale;
    }
  }, [activeLocale]);

  return (
    <StoreContext.Provider
      value={{
        widget,
        kbDetail,
        themeMode,
        nodeList,
        catalogShow,
        setCatalogShow,
        mobile: isMobile,
        locale: activeLocale,
        setLocale:
          context.setLocale && props.locale === undefined
            ? context.setLocale
            : handleSetLocale,
        authInfo,
        setNodeList,
        catalogWidth,
        tree,
        setTree,
        setCatalogWidth: value => {
          if (typeof window !== 'undefined') {
            try {
              window.localStorage.setItem(
                CATALOG_WIDTH_STORAGE_KEY,
                value.toString(),
              );
            } catch {
              // 忽略存储异常
            }
            catalogWidthListeners.forEach(cb => cb());
          }
        },
        qaModalOpen,
        setQaModalOpen,
      }}
    >
      {children}
    </StoreContext.Provider>
  );
}
