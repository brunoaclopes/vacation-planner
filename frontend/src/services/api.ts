import axios from 'axios';
import {
  CalendarResponse,
  YearConfig,
  VacationDay,
  Holiday,
  ChatMessage,
  Settings,
  OptimizationStrategy,
  VacationBlock,
} from '../types';

const api = axios.create({
  baseURL: '/api',
});

// Optional access token (server started with AUTH_TOKEN). Asked once, kept in this browser.
const TOKEN_KEY = 'vacation-planner-token';
const readToken = (): string | null => {
  try { return localStorage.getItem(TOKEN_KEY); } catch { return null; }
};
const writeToken = (token: string) => {
  try { localStorage.setItem(TOKEN_KEY, token); } catch { /* private mode */ }
};
let tokenPrompt: Promise<string | null> | null = null;

api.interceptors.request.use((config) => {
  const token = readToken();
  if (token) {
    config.headers.Authorization = `Bearer ${token}`;
  }
  return config;
});

api.interceptors.response.use(
  (response) => response,
  async (error) => {
    const config = error.config as (typeof error.config & { _authRetry?: boolean }) | undefined;
    if (error.response?.status === 401 && error.response.data?.auth_required && config && !config._authRetry) {
      // One prompt for all requests that failed at the same time.
      tokenPrompt ??= Promise.resolve(window.prompt('This Vacation Planner needs an access token:')).finally(() => {
        setTimeout(() => { tokenPrompt = null; }, 0);
      });
      const token = await tokenPrompt;
      if (token) {
        writeToken(token.trim());
        config._authRetry = true;
        return api(config);
      }
    }
    // Show the server's message instead of "Request failed with status code 400".
    const serverMessage = error.response?.data?.error;
    if (typeof serverMessage === 'string' && serverMessage) {
      error.message = serverMessage;
    }
    return Promise.reject(error);
  }
);

// Calendar
export const getCalendar = async (year: number): Promise<CalendarResponse> => {
  const response = await api.get<CalendarResponse>(`/calendar/${year}`);
  return response.data;
};

export const optimizeVacations = async (
  year: number
): Promise<{ blocks: VacationBlock[]; message: string }> => {
  const response = await api.post(`/calendar/${year}/optimize`);
  return response.data;
};

export const clearOptimizedVacations = async (year: number): Promise<void> => {
  await api.delete(`/calendar/${year}/optimized`);
};

export interface SuggestionResult {
  suggestion: string | null;
  cached?: boolean;
  ai_configured?: boolean;
}

/**
 * AI tips for the year's vacation days. With cachedOnly the server never calls the AI and
 * returns null when it has no stored answer for the current calendar.
 */
export const getVacationSuggestions = async (
  year: number,
  language: string = 'en',
  options: { cachedOnly?: boolean; signal?: AbortSignal } = {}
): Promise<SuggestionResult> => {
  const response = await api.get<SuggestionResult>(`/calendar/${year}/suggestions`, {
    params: { language, ...(options.cachedOnly ? { cached: 1 } : {}) },
    signal: options.signal,
  });
  return response.data;
};

// Vacations
export const getVacations = async (year: number): Promise<VacationDay[]> => {
  const response = await api.get<VacationDay[]>(`/vacations/${year}`);
  return response.data;
};

export const addVacation = async (
  year: number,
  date: string,
  note?: string
): Promise<void> => {
  await api.post(`/vacations/${year}`, { date, note });
};

export const removeVacation = async (
  year: number,
  date: string
): Promise<void> => {
  await api.delete(`/vacations/${year}/${date}`);
};

export const bulkUpdateVacations = async (
  year: number,
  add: string[],
  remove: string[]
): Promise<void> => {
  await api.put(`/vacations/${year}/bulk`, { add, remove });
};

// Holidays
export const getHolidays = async (year: number): Promise<Holiday[]> => {
  const response = await api.get<Holiday[]>(`/holidays/${year}`);
  return response.data;
};

export const refreshHolidays = async (year: number): Promise<{ message: string; holidays: Holiday[]; has_errors?: boolean; status?: HolidayStatus }> => {
  const response = await api.post<{ message: string; holidays: Holiday[]; has_errors?: boolean; status?: HolidayStatus }>(`/holidays/${year}/refresh`);
  return response.data;
};

// Holiday status
export interface HolidayStatus {
  year: number;
  national_loaded: boolean;
  municipal_loaded: boolean;
  national_error?: string;
  municipal_error?: string;
  last_updated: string;
  retry_count: number;
  max_retries: number;
  is_retrying: boolean;
  next_retry?: string;
  has_errors: boolean;
  company_configured?: boolean;
  company_mode?: string;
  company_name?: string;
  company_loaded?: boolean;
  company_holidays?: number;
  company_error?: string;
}

export interface CompanyCalendarPreview {
  name: string;
  total: number;
  per_year: Record<string, number>;
  holidays: Holiday[];
}

/** Downloads a company calendar without saving it, to check what it contains. */
export const previewCompanyCalendar = async (url: string): Promise<CompanyCalendarPreview> => {
  const response = await api.post<CompanyCalendarPreview>('/holidays/company/preview', { url });
  return response.data;
};

export const getHolidayStatus = async (year: number): Promise<HolidayStatus> => {
  const response = await api.get<HolidayStatus>(`/holidays/${year}/status`);
  return response.data;
};

export const getAllHolidayStatuses = async (): Promise<HolidayStatus[]> => {
  const response = await api.get<HolidayStatus[]>(`/holidays/status`);
  return response.data;
};

// Year Config
export const getYearConfig = async (year: number): Promise<YearConfig> => {
  const response = await api.get<YearConfig>(`/config/${year}`);
  return response.data;
};

export const updateYearConfig = async (
  year: number,
  config: Partial<YearConfig>
): Promise<YearConfig> => {
  const response = await api.put<YearConfig>(`/config/${year}`, config);
  return response.data;
};

export const copyYearConfig = async (
  year: number,
  sourceYear: number
): Promise<void> => {
  await api.post(`/config/${year}/copy-from/${sourceYear}`);
};

// Settings
export const getSettings = async (): Promise<Settings> => {
  const response = await api.get<Settings>('/settings');
  return response.data;
};

/** Secrets: an empty string keeps the stored value. */
export const updateSettings = async (
  settings: Partial<Settings>
): Promise<void> => {
  await api.put('/settings', settings);
};

export const getSetting = async (key: string): Promise<string> => {
  const response = await api.get<Record<string, string>>(`/settings/${key}`);
  return response.data[key];
};

export const updateSetting = async (
  key: string,
  value: string
): Promise<void> => {
  await api.put(`/settings/${key}`, { value });
};

// Chat
export const sendChatMessage = async (
  year: number,
  message: string
): Promise<{
  message: string;
  action: Record<string, unknown> | null;
  hasAction: boolean;
}> => {
  const response = await api.post(`/chat/${year}`, { message });
  return response.data;
};

export const getChatHistory = async (year: number): Promise<ChatMessage[]> => {
  const response = await api.get<ChatMessage[]>(`/chat/${year}/history`);
  return response.data;
};

export const clearChatHistory = async (year: number): Promise<void> => {
  await api.delete(`/chat/${year}/history`);
};

// AI Models
export interface AIModel {
  id: string;
  name: string;
  publisher: string;
}

export const getAvailableModels = async (): Promise<AIModel[]> => {
  const response = await api.get<AIModel[]>('/models');
  return response.data;
};

// Presets
export const getWorkWeekPresets = async (): Promise<
  Record<string, string[]>
> => {
  const response = await api.get<Record<string, string[]>>(
    '/presets/work-week'
  );
  return response.data;
};

export const getOptimizationStrategies = async (): Promise<
  OptimizationStrategy[]
> => {
  const response = await api.get<OptimizationStrategy[]>('/presets/strategies');
  return response.data;
};

// Cities for municipal holidays
export const getAvailableCities = async (): Promise<string[]> => {
  const response = await api.get<string[]>('/cities');
  return response.data;
};

// Version
export const getVersion = async (): Promise<string> => {
  try {
    const response = await api.get<{ version: string }>('/version');
    return response.data.version;
  } catch {
    return import.meta.env.VITE_APP_VERSION || 'dev';
  }
};
