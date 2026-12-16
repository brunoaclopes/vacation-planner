import React, { createContext, useContext, useState, useCallback, useEffect, useRef, ReactNode } from 'react';
import {
  CalendarResponse,
  YearConfig,
  ChatMessage,
} from '../types';
import * as api from '../services/api';
import { useI18n } from '../i18n';

interface CalendarContextType {
  year: number;
  setYear: (year: number) => void;
  calendar: CalendarResponse | null;
  loading: boolean;
  error: string | null;
  loadCalendar: (year: number) => Promise<void>;
  optimize: () => Promise<void>;
  clearOptimized: () => Promise<void>;
  addVacationDay: (date: string, note?: string) => Promise<void>;
  removeVacationDay: (date: string) => Promise<void>;
  updateConfig: (config: Partial<YearConfig>) => Promise<void>;
  chatMessages: ChatMessage[];
  sendMessage: (message: string) => Promise<void>;
  loadChatHistory: () => Promise<void>;
  clearChat: () => Promise<void>;
  chatLoading: boolean;
  // AI Suggestions
  suggestion: string | null;
  suggestionLoading: boolean;
  /** The AI is set up, so tips can be requested. */
  suggestionsAvailable: boolean;
  /** Shows stored tips for the current calendar without calling the AI. */
  loadCachedSuggestion: () => Promise<void>;
  /** Asks the AI (the server answers from its cache when it can). */
  fetchSuggestions: () => Promise<void>;
}

const CalendarContext = createContext<CalendarContextType | undefined>(undefined);

export const useCalendar = () => {
  const context = useContext(CalendarContext);
  if (!context) {
    throw new Error('useCalendar must be used within a CalendarProvider');
  }
  return context;
};

interface CalendarProviderProps {
  children: ReactNode;
}

const YEAR_KEY = 'calendarYear';

// The year the user had open last time, so a reload or a new visit returns to it.
const storedYear = (): number => {
  const current = new Date().getFullYear();
  try {
    const y = Number(localStorage.getItem(YEAR_KEY));
    // Same range as the year selector on the calendar page.
    if (Number.isInteger(y) && y >= 2025 && y <= current + 5) return y;
  } catch { /* storage unavailable */ }
  return current;
};

export const CalendarProvider: React.FC<CalendarProviderProps> = ({ children }) => {
  const [year, setYear] = useState<number>(storedYear);

  useEffect(() => {
    try { localStorage.setItem(YEAR_KEY, String(year)); } catch { /* storage unavailable */ }
  }, [year]);
  const [calendar, setCalendar] = useState<CalendarResponse | null>(null);
  const [loading, setLoading] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const [chatMessages, setChatMessages] = useState<ChatMessage[]>([]);
  const [chatLoading, setChatLoading] = useState(false);
  
  // AI Suggestions state
  const [suggestion, setSuggestion] = useState<string | null>(null);
  const [suggestionLoading, setSuggestionLoading] = useState(false);
  const [suggestionsAvailable, setSuggestionsAvailable] = useState(false);
  const suggestionAbort = useRef<AbortController | null>(null);
  
  // Get current language from i18n context
  const { language } = useI18n();

  const loadCalendar = useCallback(async (targetYear: number) => {
    setLoading(true);
    setError(null);
    try {
      const data = await api.getCalendar(targetYear);
      setCalendar(data);
      setYear(targetYear);
    } catch (err) {
      setError(err instanceof Error ? err.message : 'Failed to load calendar');
    } finally {
      setLoading(false);
    }
  }, []);

  const optimize = useCallback(async () => {
    setLoading(true);
    try {
      await api.optimizeVacations(year);
      await loadCalendar(year);
    } catch (err) {
      setError(err instanceof Error ? err.message : 'Failed to optimize');
    } finally {
      setLoading(false);
    }
  }, [year, loadCalendar]);

  const clearOptimized = useCallback(async () => {
    setLoading(true);
    try {
      await api.clearOptimizedVacations(year);
      await loadCalendar(year);
    } catch (err) {
      setError(err instanceof Error ? err.message : 'Failed to clear optimized days');
    } finally {
      setLoading(false);
    }
  }, [year, loadCalendar]);

  const addVacationDay = useCallback(async (date: string, note?: string) => {
    try {
      await api.addVacation(year, date, note);
      await loadCalendar(year);
    } catch (err) {
      setError(err instanceof Error ? err.message : 'Failed to add vacation');
    }
  }, [year, loadCalendar]);

  const removeVacationDay = useCallback(async (date: string) => {
    try {
      await api.removeVacation(year, date);
      await loadCalendar(year);
    } catch (err) {
      setError(err instanceof Error ? err.message : 'Failed to remove vacation');
    }
  }, [year, loadCalendar]);

  const updateConfig = useCallback(async (config: Partial<YearConfig>) => {
    try {
      await api.updateYearConfig(year, config);
      await loadCalendar(year);
    } catch (err) {
      setError(err instanceof Error ? err.message : 'Failed to update config');
    }
  }, [year, loadCalendar]);

  const loadChatHistory = useCallback(async () => {
    try {
      const history = await api.getChatHistory(year);
      setChatMessages(history || []);
    } catch (err) {
      console.error('Failed to load chat history:', err);
    }
  }, [year]);

  const sendMessage = useCallback(async (message: string) => {
    setChatLoading(true);
    try {
      // Add user message immediately
      const userMessage: ChatMessage = {
        id: Date.now(),
        year,
        role: 'user',
        content: message,
        created_at: new Date().toISOString(),
      };
      setChatMessages(prev => [...prev, userMessage]);

      const response = await api.sendChatMessage(year, message);
      
      // Add assistant message
      const assistantMessage: ChatMessage = {
        id: Date.now() + 1,
        year,
        role: 'assistant',
        content: response.message,
        created_at: new Date().toISOString(),
      };
      setChatMessages(prev => [...prev, assistantMessage]);

      // If there was an action, refresh the calendar
      if (response.hasAction) {
        if (response.action?.triggerOptimize) {
          await optimize();
        } else {
          await loadCalendar(year);
        }
      }
    } catch (err) {
      const errorMessage: ChatMessage = {
        id: Date.now() + 1,
        year,
        role: 'assistant',
        content: `Error: ${err instanceof Error ? err.message : 'Failed to send message'}`,
        created_at: new Date().toISOString(),
      };
      setChatMessages(prev => [...prev, errorMessage]);
    } finally {
      setChatLoading(false);
    }
  }, [year, loadCalendar, optimize]);

  const clearChat = useCallback(async () => {
    try {
      await api.clearChatHistory(year);
      setChatMessages([]);
    } catch (err) {
      console.error('Failed to clear chat:', err);
    }
  }, [year]);

  // A running AI request is cancelled when another one starts, the year changes or the
  // page goes away, so the AI server (which may handle one request at a time) is freed.
  const startSuggestionRequest = useCallback(() => {
    suggestionAbort.current?.abort();
    const controller = new AbortController();
    suggestionAbort.current = controller;
    return controller;
  }, []);

  useEffect(() => () => suggestionAbort.current?.abort(), [year]);

  const loadCachedSuggestion = useCallback(async () => {
    const controller = startSuggestionRequest();
    setSuggestionLoading(false);
    try {
      const result = await api.getVacationSuggestions(year, language, { cachedOnly: true, signal: controller.signal });
      setSuggestion(result.suggestion);
      setSuggestionsAvailable(result.ai_configured !== false);
    } catch {
      if (!controller.signal.aborted) setSuggestion(null);
    }
  }, [year, language, startSuggestionRequest]);

  const fetchSuggestions = useCallback(async () => {
    const controller = startSuggestionRequest();
    setSuggestionLoading(true);
    try {
      const result = await api.getVacationSuggestions(year, language, { signal: controller.signal });
      setSuggestion(result.suggestion);
    } catch (err) {
      if (!controller.signal.aborted) {
        setSuggestion(null);
        setError(err instanceof Error ? err.message : 'Failed to get AI suggestions');
      }
    } finally {
      if (suggestionAbort.current === controller) setSuggestionLoading(false);
    }
  }, [year, language, startSuggestionRequest]);

  return (
    <CalendarContext.Provider
      value={{
        year,
        setYear,
        calendar,
        loading,
        error,
        loadCalendar,
        optimize,
        clearOptimized,
        addVacationDay,
        removeVacationDay,
        updateConfig,
        chatMessages,
        sendMessage,
        loadChatHistory,
        clearChat,
        chatLoading,
        suggestion,
        suggestionLoading,
        suggestionsAvailable,
        loadCachedSuggestion,
        fetchSuggestions,
      }}
    >
      {children}
    </CalendarContext.Provider>
  );
};
