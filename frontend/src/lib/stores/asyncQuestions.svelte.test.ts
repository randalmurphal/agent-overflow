import { expect, it, vi } from 'vitest';
import { attachAsyncQuestionDraft, attachAsyncQuestions, questionKey, type AsyncQuestion } from './asyncQuestions.svelte';
import { getToasts } from './toast.svelte';
import { applyTransportGap } from './eventsTransportGap';
import { itemEventQueued, itemEventsSettled } from './itemEventSettlement';
import { setBindingMock } from '../../test/mocks/bindings-app';
import { noteThread } from '../transport/entityIndex';
import { HOME_BACKEND } from '../transport/backendKey';
import { TransportError } from '../transport/wsClient';

it('reloads question state after a transport gap only after earlier replay settles', async () => {
  noteThread('question-gap', HOME_BACKEND);
  const list = setBindingMock('ListAsyncQuestions', vi.fn(async () => []));
  const held = attachAsyncQuestions('question-gap');
  try {
    await vi.waitFor(() => expect(held.current).toEqual([]));
    list.mockClear();
    itemEventQueued();
    applyTransportGap({ channel: 'provider:async_questions_changed', seq: 4 });
    expect(list).not.toHaveBeenCalled();
    itemEventsSettled(1);
    await vi.waitFor(() => expect(list).toHaveBeenCalledOnce());
  } finally { held.release(); }
});

it('keeps a submit the computer accepted when storage refuses the draft', async () => {
  noteThread('question-quota', HOME_BACKEND);
  const list = setBindingMock('ListAsyncQuestions', vi.fn(async () => []));
  const submit = setBindingMock('SubmitAsyncAnswers', vi.fn(async () => undefined));
  const setItem = vi.spyOn(localStorage, 'setItem').mockImplementation(() => {
    throw new DOMException('full', 'QuotaExceededError');
  });
  const questions = attachAsyncQuestions('question-quota');
  const held = attachAsyncQuestionDraft('question-quota');
  try {
    await vi.waitFor(() => expect(questions.current).toEqual([]));
    const question = { itemId: 'q', index: 0, state: 'unanswered' } as AsyncQuestion;
    held.draft.answer(questionKey(question), 'yes');
    expect(held.draft.answers[questionKey(question)]).toBe('yes');
    list.mockClear();
    await held.draft.submit([question]);
    expect(submit).toHaveBeenCalledOnce();
    await vi.waitFor(() => expect(list).toHaveBeenCalled());
    expect(held.draft.retrying).toBe(false);
    expect(getToasts().filter(toast => toast.message.includes('could not save your answers'))).toHaveLength(1);
  } finally {
    setItem.mockRestore();
    held.release();
    questions.release();
  }
});

it('keeps unsaved answers in memory across a thread switch while storage refuses them', () => {
  noteThread('question-switch', HOME_BACKEND);
  const setItem = vi.spyOn(localStorage, 'setItem').mockImplementation(() => {
    throw new DOMException('full', 'QuotaExceededError');
  });
  try {
    const question = { itemId: 'q', index: 0 };
    const first = attachAsyncQuestionDraft('question-switch');
    first.draft.answer(questionKey(question), 'yes');
    first.release();
    const again = attachAsyncQuestionDraft('question-switch');
    expect(again.draft.answers[questionKey(question)]).toBe('yes');
    again.release();
  } finally { setItem.mockRestore(); }
});

it('keeps a timed-out submission and its send id after the last picker releases while storage refuses it', async () => {
  noteThread('question-timeout', HOME_BACKEND);
  let rejectSubmit!: (error: Error) => void;
  const submit = setBindingMock('SubmitAsyncAnswers', vi.fn()
    .mockImplementationOnce(() => new Promise((_resolve, reject) => { rejectSubmit = reject; }))
    .mockResolvedValueOnce(undefined));
  setBindingMock('ListAsyncQuestions', vi.fn(async () => []));
  const setItem = vi.spyOn(localStorage, 'setItem').mockImplementation(() => {
    throw new DOMException('full', 'QuotaExceededError');
  });
  try {
    const question = { itemId: 'q', index: 0, state: 'unanswered' } as AsyncQuestion;
    const first = attachAsyncQuestionDraft('question-timeout');
    first.draft.answer(questionKey(question), 'yes');
    const sent = first.draft.submit([question]);
    first.release();
    rejectSubmit(new TransportError('timeout', 'timed out'));
    await expect(sent).rejects.toThrow('timed out');
    const again = attachAsyncQuestionDraft('question-timeout');
    expect(again.draft.retrying).toBe(true);
    await again.draft.submit([question]);
    expect(submit).toHaveBeenCalledTimes(2);
    expect(submit.mock.calls[1][1]).toBe(submit.mock.calls[0][1]);
    again.release();
  } finally { setItem.mockRestore(); }
});
